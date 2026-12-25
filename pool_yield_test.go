// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"testing"
	"time"
)

// A pool head that waits only for capacity lets later waiters pass
// (🎯T61). Lab job 7807 asked for cpu=6 on a machine with none free, and lab
// stood idle for over 90 minutes with a job behind it that needed no CPU.
//
// runLabHead runs that head against a fake clock: step is called between
// its visits, with the time since it started, until step returns capacity
// for it. runLabHead returns, once the head holds both leases, how long
// that took.
type labHead struct {
	l     *Ledger
	clock *fakeClock
	src   *fakeCapacitySource
	id    int64 // the head's row in lab
	start time.Duration
	size  int // lab's slots
	// idle is added to each of the head's pauses while a test has nothing
	// to watch for. Kept well inside a lease term.
	idle   time.Duration
	setup  func() // runs before the head joins
	onRead func() // runs inside the head's reading of capacity
	onStep func() // runs before each step
}

var labHeadNeeds = CapacityNeeds{CPUCores: 6}

const labIdle = 5 * time.Second

func (h *labHead) Endpoint() string { return h.src.Endpoint() }

func (h *labHead) Read() (CapacityReading, error) {
	if h.onRead != nil {
		h.onRead()
	}
	return h.src.Read()
}

func newLabHead(t *testing.T) *labHead {
	t.Helper()
	clock := newFakeClock()
	return &labHead{l: testLedger(t, clock), clock: clock, start: clock.up, size: 1,
		src: &fakeCapacitySource{reading: CapacityReading{Available: true, FreeCPU: 2}}}
}

func runLabHead(t *testing.T, step func(h *labHead, since time.Duration)) {
	t.Helper()
	newLabHead(t).run(t, step)
}

func (h *labHead) run(t *testing.T, step func(h *labHead, since time.Duration)) time.Duration {
	t.Helper()
	if h.setup != nil {
		h.setup()
	}
	h.l.sleep = func(d time.Duration) {
		if h.id == 0 {
			q, err := h.l.Queue("lab")
			if err != nil || len(q) != 1 {
				t.Fatalf("lab queue = (%v, %v), want the head alone", q, err)
			}
			h.id = q[0]
		}
		h.clock.up += d + h.idle
		if h.clock.up-h.start > 3*time.Hour {
			t.Fatal("the head was never admitted")
		}
		if h.onStep != nil {
			h.onStep()
		}
		step(h, h.clock.up-h.start)
	}
	pool, capacity, err := h.l.AcquirePoolWithCapacity(&AcquirePoolWithCapacityArgs{
		Pool:     AcquireArgs{LeaseRequest: LeaseRequest{Pool: "lab", Owner: "head"}, Size: h.size},
		Capacity: AcquireCapacityArgs{LeaseRequest: LeaseRequest{Owner: "head"}, Needs: labHeadNeeds, Source: h},
	})
	if err != nil {
		t.Fatal(err)
	}
	took := h.clock.up - h.start
	pool.Release()
	capacity.Release()
	return took
}

func (h *labHead) free(cores float64) {
	h.src.Set(CapacityReading{Available: true, FreeCPU: cores})
}

// labWaiter reads the head's or a later job's entry from cv -pools.
func labWaiter(t *testing.T, l *Ledger, id int64) LeaseSnapshot {
	t.Helper()
	snaps, err := l.PoolSnapshots(nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range snaps {
		for _, w := range p.Waiters {
			if w.ID == id {
				return w
			}
		}
	}
	t.Fatalf("lease %d is not waiting", id)
	return LeaseSnapshot{}
}

func TestAPoolHeadShortOfCapacityLetsLaterJobsPassAndGoesNext(t *testing.T) {
	var first, second int64
	var firstAt, freedAt time.Duration
	var heldTurn, letPass bool
	runLabHead(t, func(h *labHead, since time.Duration) {
		switch {
		case first == 0:
			first = enqueue(t, h.l, "lab", 0)
			second = enqueue(t, h.l, "lab", 0)
		case firstAt == 0:
			if visit(t, h.l, second, 1) == StandingHolding {
				t.Fatal("the second later job passed the first")
			}
			w := labWaiter(t, h.l, h.id)
			if w.QueuePos != 1 {
				t.Fatalf("the head fell to place %d", w.QueuePos)
			}
			if w.WaitsFor == "cpu=6" {
				heldTurn = heldTurn || !w.LetsPass
				letPass = letPass || w.LetsPass
			}
			if visit(t, h.l, first, 1) == StandingHolding {
				firstAt = since
			}
		case since < firstAt+time.Minute:
			// The first later job runs for a minute.
			h.idle = labIdle
			renew(t, h.l, h.clock, first)
			visit(t, h.l, second, 1)
			if since > firstAt+time.Second {
				if q, _ := h.l.Queue(capacityPoolName); len(q) != 0 {
					t.Fatalf("the head reserves capacity while lab is busy: %v", q)
				}
			}
			h.free(8) // capacity returns while lab is busy
		case freedAt == 0:
			h.idle = 0
			// Lab frees with capacity there: the head goes next, before
			// the later job that was also waiting.
			if err := h.l.End(first); err != nil {
				t.Fatal(err)
			}
			freedAt = since
			if visit(t, h.l, second, 1) == StandingHolding {
				t.Fatal("a later job took lab again as soon as it freed")
			}
		case since > freedAt+time.Second:
			t.Fatal("lab was free and capacity fit, but the head did not start")
		}
	})
	if !heldTurn || !letPass {
		t.Errorf("cv -pools showed the head holding the turn: %v, letting others pass: %v; want both, in that order", heldTurn, letPass)
	}
	if firstAt < poolTurnGrace || firstAt > poolTurnGrace+2*time.Second {
		t.Errorf("a later job passed after %s, want just over %s", firstAt, poolTurnGrace)
	}
}

// Each time the pool frees, the head has the turn to itself again for the
// grace time: a stream of later jobs does not run back to back past it.
func TestAPoolHeadIsAskedFirstEachTimeThePoolFrees(t *testing.T) {
	var holding, waiting int64
	var freedAt time.Duration
	passes := 0
	runLabHead(t, func(h *labHead, since time.Duration) {
		if passes == 3 {
			h.free(8)
			return
		}
		if waiting == 0 {
			waiting = enqueue(t, h.l, "lab", 0)
		}
		if holding != 0 {
			if err := h.l.End(holding); err != nil {
				t.Fatal(err)
			}
			holding, freedAt = 0, since
			return
		}
		if visit(t, h.l, waiting, 1) == StandingHolding {
			if since-freedAt < poolTurnGrace {
				t.Fatalf("pass %d came %s after lab freed, want at least %s", passes+1, since-freedAt, poolTurnGrace)
			}
			passes++
			holding, waiting, freedAt = waiting, 0, since
			if passes == 3 {
				if err := h.l.End(holding); err != nil {
					t.Fatal(err)
				}
			}
		}
	})
}

// While the capacity queue drains for the head, later pool jobs wait too:
// otherwise one could take the pool just as the capacity collects.
func TestAPoolHeadHoldsTheTurnWhileCapacityDrainsForIt(t *testing.T) {
	var holder, later int64
	runLabHead(t, func(h *labHead, since time.Duration) {
		if holder == 0 {
			needs := CapacityNeeds{CPUCores: 2}
			holder = enqueueNeeds(t, h.l, 5, needs)
			if st, _, err := h.l.tryAdmitCapacity(holder, CapacityReading{Available: true, FreeCPU: 8}, needs); err != nil || st != StandingHolding {
				t.Fatalf("capacity holder: (%d, %v)", st, err)
			}
		}
		renew(t, h.l, h.clock, holder)
		h.idle = labIdle
		if since < capacityHeadDrainAfter+10*time.Second {
			return
		}
		if later == 0 {
			later = enqueue(t, h.l, "lab", 0)
		}
		if visit(t, h.l, later, 1) == StandingHolding {
			t.Fatalf("a later job took lab %s into the drain", since-capacityHeadDrainAfter)
		}
		if w := labWaiter(t, h.l, h.id); w.LetsPass {
			t.Fatal("the head lets others pass during its own drain")
		}
		if since > capacityHeadDrainAfter+5*time.Minute {
			h.free(8)
		}
	})
}

// A head that let a [preempt: kill] job pass does not then stop it.
func TestAPoolHeadDoesNotPreemptTheJobItLetPass(t *testing.T) {
	var passer int64
	var passedAt time.Duration
	runLabHead(t, func(h *labHead, since time.Duration) {
		if since < 10*time.Minute {
			h.idle = labIdle
			return // age the head well past the later job's priority
		}
		h.idle = 0
		if passer == 0 {
			var err error
			if passer, err = h.l.Enqueue(&LeaseRequest{Pool: "lab", Owner: "passer", Preempt: PreemptKill}); err != nil {
				t.Fatal(err)
			}
			// No capacity holder: the drain ends within one sample life.
			h.free(2)
		}
		if passedAt == 0 {
			if visit(t, h.l, passer, 1) == StandingHolding {
				passedAt = since
			}
			return
		}
		renew(t, h.l, h.clock, passer)
		if action, _, err := h.l.pollPreemptAction(passer, false); err != nil || action != "" {
			t.Fatalf("the job that passed was told to stop: (%q, %v)", action, err)
		}
		if since > passedAt+10*time.Second {
			h.free(8)
			if err := h.l.End(passer); err != nil {
				t.Fatal(err)
			}
		}
	})
	if passedAt == 0 {
		t.Fatal("nothing passed the head")
	}
}

// Four of a six-slot pool's free places were taken by waiters short of
// capacity, and a job that needed none waited behind them (job 9522).
func TestWaitersShortOfCapacityDoNotUseUpAPoolsFreeSlots(t *testing.T) {
	l := testLedger(t, newFakeClock())
	short1, short2 := enqueue(t, l, "default", 0), enqueue(t, l, "default", 0)
	plain := enqueue(t, l, "default", 0)
	last := enqueue(t, l, "default", 0)
	if visit(t, l, plain, 2) != StandingWaiting {
		t.Fatal("a waiter passed two that hold their turns")
	}
	for _, id := range []int64{short1, short2} {
		if err := l.setPoolWait(id, poolWait{needs: labHeadNeeds, atTurn: true, yields: true}, false); err != nil {
			t.Fatal(err)
		}
	}
	if visit(t, l, plain, 2) != StandingHolding || visit(t, l, last, 2) != StandingHolding {
		t.Fatal("two jobs did not get the two free slots past waiters short of capacity")
	}
	// The size still holds for a waiter that yielded.
	if visit(t, l, short1, 2) != StandingWaiting {
		t.Fatal("the pool took a third holder")
	}
}

// holdCapacity puts a cpu=2 job in the capacity queue's holders, on a
// machine with free cores before it.
func (h *labHead) holdCapacity(t *testing.T, free float64) int64 {
	t.Helper()
	needs := CapacityNeeds{CPUCores: 2}
	id := enqueueNeeds(t, h.l, 0, needs)
	st, _, err := h.l.tryAdmitCapacity(id, CapacityReading{Available: true, FreeCPU: free}, needs)
	if err != nil || st != StandingHolding {
		t.Fatalf("capacity holder: (%d, %v)", st, err)
	}
	return id
}

// Jobs passing through lab for half an hour each, with the grace time one
// whole drain cycle, must not take the pool through every drain window
// while a stream of small jobs keeps the machine full.
func TestAPoolHeadIsNotStarvedByJobsPassingThroughItsDrainWindows(t *testing.T) {
	const passRun, smallRun = 30 * time.Minute, 20 * time.Minute
	small := CapacityNeeds{CPUCores: 2}
	type job struct {
		id   int64
		ends time.Duration
	}
	var running []job
	var smallWaiter, waiter, passer int64
	var passerEnds time.Duration
	passes := 0
	h := newLabHead(t)
	h.setup = func() {
		for i, ends := range []time.Duration{5, 10, 15, 20} {
			running = append(running, job{h.holdCapacity(t, float64(8-2*i)), ends * time.Minute})
		}
		h.free(0)
	}
	h.idle = labIdle
	took := h.run(t, func(h *labHead, since time.Duration) {
		kept := running[:0]
		for _, j := range running {
			if since >= j.ends {
				if err := h.l.End(j.id); err != nil {
					t.Fatal(err)
				}
				continue
			}
			renew(t, h.l, h.clock, j.id)
			kept = append(kept, j)
		}
		running = kept
		reading := func() CapacityReading {
			return CapacityReading{Available: true, FreeCPU: float64(8 - 2*len(running))}
		}
		if smallWaiter == 0 {
			smallWaiter = enqueueNeeds(t, h.l, 0, small)
		}
		st, _, err := h.l.tryAdmitCapacity(smallWaiter, reading(), small)
		if err != nil {
			t.Fatal(err)
		}
		if st == StandingHolding {
			running = append(running, job{smallWaiter, since + smallRun})
			smallWaiter = 0
		}
		h.src.Set(reading())

		if passer != 0 {
			renew(t, h.l, h.clock, passer)
			if since >= passerEnds {
				if err := h.l.End(passer); err != nil {
					t.Fatal(err)
				}
				passer = 0
			}
			return
		}
		if waiter == 0 {
			waiter = enqueue(t, h.l, "lab", 0)
		}
		if visit(t, h.l, waiter, 1) == StandingHolding {
			passer, waiter, passerEnds = waiter, 0, since+passRun
			passes++
		}
	})
	if passes == 0 {
		t.Fatal("nothing passed the head")
	}
	if bound := poolTurnGrace + passRun + smallRun + time.Minute; took > bound {
		t.Errorf("the head started after %s and %d passing jobs, want within %s", took, passes, bound)
	}
}

// A drain that never collects enough ends once the head has spent its
// window in the queue. Time another job has the pool is not part of it.
func TestAPoolHeadsDrainWindowEndsAtItsLimit(t *testing.T) {
	const interruptFor = 40 * time.Minute
	var holder, outranks, later int64
	var interruptedAt, interruptEnded, passedAt time.Duration
	h := newLabHead(t)
	h.setup = func() { holder = h.holdCapacity(t, 8) }
	h.idle = labIdle
	h.run(t, func(h *labHead, since time.Duration) {
		if passedAt != 0 {
			h.free(8)
			return
		}
		renew(t, h.l, h.clock, holder)
		switch {
		case since < capacityHeadDrainAfter+5*time.Minute:
			if since > capacityHeadDrainAfter+time.Minute && later == 0 {
				later = enqueue(t, h.l, "lab", 0)
			}
		case interruptedAt == 0:
			// A job that outranks the head takes lab mid-drain.
			outranks = enqueue(t, h.l, "lab", 1000)
			if visit(t, h.l, outranks, 1) != StandingHolding {
				t.Fatal("a job that outranks the head could not take lab")
			}
			interruptedAt = since
		case since < interruptedAt+interruptFor:
			renew(t, h.l, h.clock, outranks)
		case interruptEnded == 0:
			if err := h.l.End(outranks); err != nil {
				t.Fatal(err)
			}
			interruptEnded = since
		}
		if later != 0 && visit(t, h.l, later, 1) == StandingHolding {
			passedAt = since
			if err := h.l.End(later); err != nil {
				t.Fatal(err)
			}
		}
	})
	left := capacityDrainLimit - (interruptedAt - capacityHeadDrainAfter)
	want := interruptEnded + left
	// The head counts up to its last visit, so each step can add one.
	if passedAt < want-labIdle || passedAt > want+4*labIdle {
		t.Errorf("a later job passed at %s, want %s: the %s the drain had left when lab came back at %s",
			passedAt, want, left, interruptEnded)
	}
}

// A capacity row that lapses in the middle of a drain is rejoined before
// the head decides anything: the drain goes on.
func TestAPoolHeadKeepsItsDrainWhenItsCapacityRowLapses(t *testing.T) {
	var holder, later int64
	var lapsedAt time.Duration
	h := newLabHead(t)
	h.setup = func() { holder = h.holdCapacity(t, 8) }
	h.idle = labIdle
	h.run(t, func(h *labHead, since time.Duration) {
		renew(t, h.l, h.clock, holder)
		if since < capacityHeadDrainAfter+time.Minute {
			return
		}
		h.idle = 0
		if later == 0 {
			later = enqueue(t, h.l, "lab", 0)
		}
		if visit(t, h.l, later, 1) == StandingHolding {
			t.Fatalf("a later job took lab %s after the head's capacity row lapsed", since-lapsedAt)
		}
		if lapsedAt == 0 {
			q, err := h.l.Queue(capacityPoolName)
			if err != nil || len(q) != 1 {
				t.Fatalf("capacity queue = (%v, %v), want the head", q, err)
			}
			if err := h.l.End(q[0]); err != nil {
				t.Fatal(err)
			}
			lapsedAt = since
			return
		}
		if w := labWaiter(t, h.l, h.id); w.LetsPass {
			t.Fatal("the head lets others pass after its capacity row lapsed mid-drain")
		}
		if since > lapsedAt+10*time.Second {
			h.free(8)
			if err := h.l.End(later); err != nil {
				t.Fatal(err)
			}
		}
	})
	if lapsedAt == 0 {
		t.Fatal("the drain was never reached")
	}
}

func TestALapsedCapacityWaiterRejoinsBeforeItSleeps(t *testing.T) {
	clock := newFakeClock()
	l := testLedger(t, clock)
	src := &fakeCapacitySource{reading: CapacityReading{Available: true, FreeCPU: 1}}
	sleeps := 0
	l.sleep = func(d time.Duration) {
		clock.up += d
		q, err := l.Queue(capacityPoolName)
		if err != nil {
			t.Fatal(err)
		}
		if len(q) != 1 {
			t.Fatalf("pause %d left the waiter out of the queue: %v", sleeps+1, q)
		}
		switch sleeps++; sleeps {
		case 1:
			if err := l.End(q[0]); err != nil {
				t.Fatal(err)
			}
		case 3:
			src.Set(CapacityReading{Available: true, FreeCPU: 8})
		}
	}
	lease, err := l.AcquireCapacity(&AcquireCapacityArgs{LeaseRequest: LeaseRequest{Owner: "job"}, Needs: labHeadNeeds, Source: src})
	if err != nil {
		t.Fatal(err)
	}
	lease.Release()
}

// A job that takes the last free slot ends the head's passing: the head is
// asked first again, for the whole grace time, even when the job was gone
// before the head next looked. That goes for a job ahead of the head too.
func TestAPoolHeadPassedByALaterJobGetsItsGraceAgain(t *testing.T) {
	for _, c := range []struct {
		name   string
		size   int
		onRead bool // it passes while the head is reading capacity
		rank   int  // its priority; the head's is 0
	}{
		{name: "quick job", size: 1},
		{name: "quick job during the capacity read", size: 1, onRead: true},
		{name: "the last slot of two", size: 2},
		{name: "a quick job that outranks the head", size: 1, rank: 1000},
	} {
		t.Run(c.name, func(t *testing.T) {
			var second int64
			var passedAt, secondAt time.Duration
			h := newLabHead(t)
			h.size = c.size
			if c.size > 1 {
				// A long job has the other slot throughout.
				var long int64
				h.setup = func() {
					long = enqueue(t, h.l, "lab", 0)
					if visit(t, h.l, long, c.size) != StandingHolding {
						t.Fatal("lab was not free")
					}
				}
				h.onStep = func() { renew(t, h.l, h.clock, long) }
			}
			pass := func(since time.Duration) {
				passer := enqueue(t, h.l, "lab", c.rank)
				if visit(t, h.l, passer, c.size) != StandingHolding {
					t.Fatal("nothing could pass the head")
				}
				passedAt = since
				if w := labWaiter(t, h.l, h.id); w.WaitsFor != "" || w.LetsPass {
					t.Fatalf("cv -pools still shows the passed head as %+v", w)
				}
				if err := h.l.End(passer); err != nil {
					t.Fatal(err)
				}
				second = enqueue(t, h.l, "lab", 0)
				if visit(t, h.l, second, c.size) == StandingHolding {
					t.Fatal("a second job passed the head at once")
				}
			}
			yielding := func() bool { return passedAt == 0 && h.id != 0 && labWaiter(t, h.l, h.id).LetsPass }
			if c.onRead {
				h.onRead = func() {
					if yielding() {
						pass(h.clock.up - h.start)
					}
				}
			}
			h.run(t, func(h *labHead, since time.Duration) {
				if passedAt == 0 {
					if !c.onRead && yielding() {
						pass(since)
					}
					return
				}
				if secondAt != 0 {
					return
				}
				if visit(t, h.l, second, c.size) == StandingHolding {
					secondAt = since
					h.free(8)
					if err := h.l.End(second); err != nil {
						t.Fatal(err)
					}
				}
			})
			if waited := secondAt - passedAt; waited < poolTurnGrace || waited > poolTurnGrace+2*time.Second {
				t.Errorf("the next job passed %s after the first, want just over %s", waited, poolTurnGrace)
			}
		})
	}
}

// The head's own write, decided before it was passed, does not put back
// what the admission cleared.
func TestAPoolHeadsRecordDoesNotUndoBeingPassed(t *testing.T) {
	l := testLedger(t, newFakeClock())
	head := enqueue(t, l, "lab", 0)
	yielding := poolWait{needs: labHeadNeeds, atTurn: true, yields: true}
	if err := l.setPoolWait(head, yielding, false); err != nil {
		t.Fatal(err)
	}
	if visit(t, l, enqueue(t, l, "lab", 0), 1) != StandingHolding {
		t.Fatal("nothing passed the head")
	}
	if err := l.setPoolWait(head, yielding, true); err != nil {
		t.Fatal(err)
	}
	if w := labWaiter(t, l, head); w.WaitsFor != "" || w.LetsPass {
		t.Fatalf("the passed head's row was put back: %+v", w)
	}
}

// A later job that needs less, and fits, takes capacity and the pool past
// the head, by the same wait a rule with both uses.
func TestAPoolHeadLetsAJobWithSmallerNeedsPass(t *testing.T) {
	passed := false
	runLabHead(t, func(h *labHead, since time.Duration) {
		if passed || !labWaiter(t, h.l, h.id).LetsPass {
			return
		}
		outer := h.l.sleep
		defer func() { h.l.sleep = outer }()
		h.l.sleep = func(time.Duration) { t.Fatal("the smaller job had to wait") }
		pool, capacity, err := h.l.AcquirePoolWithCapacity(&AcquirePoolWithCapacityArgs{
			Pool:     AcquireArgs{LeaseRequest: LeaseRequest{Pool: "lab", Owner: "smaller"}, Size: 1},
			Capacity: AcquireCapacityArgs{LeaseRequest: LeaseRequest{Owner: "smaller"}, Needs: CapacityNeeds{CPUCores: 1}, Source: h.src},
		})
		if err != nil {
			t.Fatal(err)
		}
		pool.Release()
		capacity.Release()
		passed = true
		h.free(8)
	})
	if !passed {
		t.Fatal("the head never let others pass")
	}
}

// A head that loses the pool's turn while still holding it, to a job that
// outranks it, gets the whole grace time again when lab frees.
func TestAPoolHeadOutrankedBeforeItYieldsGetsItsGraceAgain(t *testing.T) {
	const run = 5 * time.Minute
	var outranks, later int64
	var tookAt, freedAt, passedAt time.Duration
	h := newLabHead(t)
	h.run(t, func(h *labHead, since time.Duration) {
		switch {
		case outranks == 0:
			outranks = enqueue(t, h.l, "lab", 1000)
			if visit(t, h.l, outranks, 1) != StandingHolding {
				t.Fatal("a job that outranks the head could not take lab")
			}
			tookAt, h.idle = since, labIdle
		case since < tookAt+run:
			renew(t, h.l, h.clock, outranks)
		case freedAt == 0:
			if err := h.l.End(outranks); err != nil {
				t.Fatal(err)
			}
			freedAt, h.idle = since, 0
			later = enqueue(t, h.l, "lab", 0)
		case passedAt == 0:
			if visit(t, h.l, later, 1) == StandingHolding {
				passedAt = since
				h.free(8)
				if err := h.l.End(later); err != nil {
					t.Fatal(err)
				}
			}
		}
	})
	if waited := passedAt - freedAt; waited < poolTurnGrace || waited > poolTurnGrace+2*time.Second {
		t.Errorf("a later job passed %s after lab freed, want just over %s", waited, poolTurnGrace)
	}
}

// With a slot still free after a pass, the head has lost nothing: it goes
// on letting others pass, and the next one need not wait.
func TestAPoolHeadGoesOnYieldingWhileASlotIsStillFree(t *testing.T) {
	l := testLedger(t, newFakeClock())
	head := enqueue(t, l, "lab", 0)
	if err := l.setPoolWait(head, poolWait{needs: labHeadNeeds, atTurn: true, yields: true}, false); err != nil {
		t.Fatal(err)
	}
	if visit(t, l, enqueue(t, l, "lab", 0), 3) != StandingHolding {
		t.Fatal("nothing passed the head")
	}
	if !labWaiter(t, l, head).LetsPass {
		t.Fatal("the head stopped letting others pass with two slots free")
	}
	if visit(t, l, enqueue(t, l, "lab", 0), 3) != StandingHolding {
		t.Fatal("a second job waited behind the head with a slot free for each")
	}
}

// Behind a head that lets others pass, the others still go in their own
// order.
func TestAPoolHeadThatYieldsLeavesTheOrderBehindIt(t *testing.T) {
	l := testLedger(t, newFakeClock())
	head := enqueue(t, l, "lab", 10)
	low := enqueue(t, l, "lab", 0)
	high := enqueue(t, l, "lab", 5)
	if err := l.setPoolWait(head, poolWait{needs: labHeadNeeds, atTurn: true, yields: true}, false); err != nil {
		t.Fatal(err)
	}
	if visit(t, l, low, 1) != StandingWaiting {
		t.Fatal("the lower priority job went first")
	}
	if visit(t, l, high, 1) != StandingHolding {
		t.Fatal("the higher priority job did not pass the head")
	}
}
