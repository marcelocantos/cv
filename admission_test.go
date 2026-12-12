// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// budget is admission settings with a budget of cores and the stock
// default and limit for jobs with no history.
func budget(cores float64) *AdmissionSettings {
	return &AdmissionSettings{Cores: cores, DefaultCores: defaultJobCores, UnknownJobs: unknownJobsAtOnce}
}

// queueJob puts job in the admission queue with an estimate of cores from
// source.
func queueJob(t *testing.T, l *Ledger, job string, cores float64, source string, priority int) int64 {
	t.Helper()
	id, err := l.Enqueue(&LeaseRequest{
		Pool: coresPoolName, Priority: priority, Owner: "job " + job, JobID: job,
		Grant: coreGrant{Cores: cores, Source: source}.text(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// knock is one visit of a queued job.
func knock(t *testing.T, l *Ledger, id int64, s *AdmissionSettings) (Standing, coreGrant) {
	t.Helper()
	standing, grant, err := l.tryAdmitCores(id, s, loadSignal{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return standing, grant
}

// admitNow queues job and expects it admitted at once.
func admitNow(t *testing.T, l *Ledger, job string, cores float64, source string, s *AdmissionSettings) int64 {
	t.Helper()
	id := queueJob(t, l, job, cores, source, 0)
	if standing, grant := knock(t, l, id, s); standing != StandingHolding {
		t.Fatalf("job %s (%g cores): not admitted: %s", job, cores, grant.Reason)
	}
	return id
}

// mustWait expects a visit to leave the job queued, and returns why.
func mustWait(t *testing.T, l *Ledger, id int64, s *AdmissionSettings) string {
	t.Helper()
	standing, grant := knock(t, l, id, s)
	if standing != StandingWaiting {
		t.Fatalf("lease %d: standing %d, want waiting", id, standing)
	}
	return grant.Reason
}

func TestJobsAreAdmittedUpToTheBudgetAndNoFurther(t *testing.T) {
	l := testLedger(t, newFakeClock())
	s := budget(16)
	var running []int64
	for _, job := range []string{"2301", "2302", "2303", "2305"} {
		cores := 4.0
		if job == "2305" {
			cores = 2
		}
		running = append(running, admitNow(t, l, job, cores, EstimateHistory, s))
	}
	// 14 of 16 are reserved: 6 more do not fit, and the job says who has them.
	waiter := queueJob(t, l, "2310", 6, EstimateHistory, 0)
	if got, want := mustWait(t, l, waiter, s), "waiting for 6 cores; 14 of 16 in use by jobs 2301, 2302, 2303, 2305"; got != want {
		t.Fatalf("reason = %q, want %q", got, want)
	}
	if adm, err := l.JobAdmission("2310"); err != nil || adm == nil || !adm.Queued || adm.Cores != 6 || adm.Source != EstimateHistory {
		t.Fatalf("JobAdmission(2310) = %+v, %v; want queued on 6 cores from history", adm, err)
	}
	// One 4-core job ends: 10 + 6 fit exactly.
	if err := l.End(running[0]); err != nil {
		t.Fatal(err)
	}
	if standing, grant := knock(t, l, waiter, s); standing != StandingHolding || grant.Forced {
		t.Fatalf("after 4 cores were freed: standing %d, grant %+v; want admitted, not forced", standing, grant)
	}
	if adm, _ := l.JobAdmission("2310"); adm == nil || adm.Queued || adm.Reason != "" {
		t.Fatalf("JobAdmission(2310) after admission = %+v, want not queued", adm)
	}
}

func TestNothingPassesTheHeadOfTheQueue(t *testing.T) {
	l := testLedger(t, newFakeClock())
	s := budget(8)
	admitNow(t, l, "1", 6, EstimateHistory, s)
	head := queueJob(t, l, "2", 4, EstimateHistory, 0)
	small := queueJob(t, l, "3", 1, EstimateHistory, 0)
	mustWait(t, l, head, s)
	// One core would fit beside the six, but the head would then wait
	// behind every small job that arrived after it.
	if got := mustWait(t, l, small, s); !strings.HasSuffix(got, "; 1 job ahead") {
		t.Fatalf("the job behind the head waits with %q, want it to say 1 job is ahead", got)
	}
}

func TestAHigherPriorityJobIsAdmittedFirst(t *testing.T) {
	l := testLedger(t, newFakeClock())
	s := budget(4)
	holder := admitNow(t, l, "1", 4, EstimateHistory, s)
	low := queueJob(t, l, "2", 4, EstimateHistory, 0)
	high := queueJob(t, l, "3", 4, EstimateHistory, 5)
	mustWait(t, l, low, s)
	mustWait(t, l, high, s)
	if err := l.End(holder); err != nil {
		t.Fatal(err)
	}
	mustWait(t, l, low, s)
	if standing, _ := knock(t, l, high, s); standing != StandingHolding {
		t.Fatal("the higher-priority job was not admitted when the cores came free")
	}
}

func TestAJobTooBigForTheBudgetRunsAlone(t *testing.T) {
	l := testLedger(t, newFakeClock())
	s := budget(8)
	small := admitNow(t, l, "1", 0.5, EstimateHistory, s)
	big := queueJob(t, l, "2", 20, EstimateDeclared, 0)
	if got, want := mustWait(t, l, big, s), "waiting for 8 cores; 0.5 of 8 in use by job 1"; got != want {
		t.Fatalf("reason = %q, want %q", got, want)
	}
	if err := l.End(small); err != nil {
		t.Fatal(err)
	}
	if standing, grant := knock(t, l, big, s); standing != StandingHolding || grant.Forced {
		t.Fatalf("a job bigger than the budget on an empty machine: standing %d, grant %+v; want admitted", standing, grant)
	}
	// And while it runs, nothing else starts.
	next := queueJob(t, l, "3", 0.1, EstimateHistory, 0)
	mustWait(t, l, next, s)
}

// keepFor moves the clock on by d in steps short enough that the leases
// in keep stay renewed, visiting waiter at each step. It returns the
// waiter's standing at the end.
func keepFor(t *testing.T, l *Ledger, clock *fakeClock, d time.Duration, s *AdmissionSettings, waiter int64, keep ...int64) (Standing, coreGrant) {
	t.Helper()
	const step = 10 * time.Second
	var standing Standing
	var grant coreGrant
	for end := clock.up + d; clock.up < end; {
		clock.up += step
		for _, id := range keep {
			if !renew(t, l, clock, id) {
				t.Fatalf("lease %d lapsed while the test kept it", id)
			}
		}
		if standing, grant = knock(t, l, waiter, s); standing != StandingWaiting {
			return standing, grant
		}
	}
	return standing, grant
}

func TestAStalledQueueAdmitsItsHead(t *testing.T) {
	clock := newFakeClock()
	l := testLedger(t, clock)
	s := budget(8)
	long := admitNow(t, l, "1", 8, EstimateHistory, s)
	head := queueJob(t, l, "2", 4, EstimateHistory, 0)
	behind := queueJob(t, l, "3", 4, EstimateHistory, 0)

	// Just short of the limit it still waits.
	if standing, _ := keepFor(t, l, clock, admissionStallAfter-20*time.Second, s, head, long, behind); standing != StandingWaiting {
		t.Fatal("the head was admitted before the queue had stalled for long enough")
	}
	standing, grant := keepFor(t, l, clock, 30*time.Second, s, head, long, behind)
	if standing != StandingHolding || !grant.Forced {
		t.Fatalf("after %s with no admission: standing %d, grant %+v; want the head admitted, marked forced", admissionStallAfter, standing, grant)
	}
	if adm, _ := l.JobAdmission("2"); adm == nil || !adm.Forced {
		t.Fatalf("JobAdmission(2) = %+v, want it to say the job was forced in", adm)
	}
	// One job per interval: the next waits a full interval of its own,
	// counted from this admission.
	if standing, _ := keepFor(t, l, clock, admissionStallAfter-20*time.Second, s, behind, long, head); standing != StandingWaiting {
		t.Fatal("a second job was forced in before another interval had passed")
	}
}

func TestOnlySoManyJobsWithNoHistoryRunAtOnce(t *testing.T) {
	clock := newFakeClock()
	l := testLedger(t, clock)
	s := budget(64)
	a := admitNow(t, l, "1", 4, EstimateDefault, s)
	b := admitNow(t, l, "2", 4, EstimateDefault, s)
	third := queueJob(t, l, "3", 4, EstimateDefault, 0)
	if got := mustWait(t, l, third, s); !strings.Contains(got, "no history") || !strings.Contains(got, "jobs 1, 2") {
		t.Fatalf("reason = %q, want it to say two jobs with no history are running and name them", got)
	}
	// A job cv has measured is not what the limit is about: it starts,
	// though it queued behind the held one.
	known := queueJob(t, l, "4", 4, EstimateHistory, 0)
	if standing, _ := knock(t, l, known, s); standing != StandingHolding {
		t.Fatal("a job with history waited behind a job held only by the limit on jobs without")
	}
	// The limit holds a job for a while, not for ever.
	if standing, _ := keepFor(t, l, clock, admissionStallAfter+10*time.Second, s, third, a, b, known); standing != StandingHolding {
		t.Fatalf("after %s the job with no history is still held by the limit", admissionStallAfter)
	}
}

func TestARunningJobWithoutAReservationCountsForACore(t *testing.T) {
	l := testLedger(t, newFakeClock())
	s := budget(2)
	// A job a cv from before admission is running: it holds its liveness
	// lease and nothing else.
	old, err := l.ClaimImmediate(&LeaseRequest{Pool: jobPool("77"), Owner: "job 77", JobID: "77"})
	if err != nil {
		t.Fatal(err)
	}
	waiter := queueJob(t, l, "78", 2, EstimateHistory, 0)
	if got, want := mustWait(t, l, waiter, s), "waiting for 2 cores; 1 of 2 in use (1 running job without a reservation counted at 1 core each)"; got != want {
		t.Fatalf("reason = %q, want %q", got, want)
	}
	if err := l.End(old); err != nil {
		t.Fatal(err)
	}
	if standing, _ := knock(t, l, waiter, s); standing != StandingHolding {
		t.Fatal("not admitted once the old job had ended")
	}
	l.End(waiter)
	// A job from a cv that admits its jobs, that has not reached the queue
	// (it is waiting for a pool, say), reserves nothing.
	if _, err := l.ClaimImmediate(&LeaseRequest{Pool: jobPool("80"), Owner: "job 80", JobID: "80", Grant: jobAdmitsMarker}); err != nil {
		t.Fatal(err)
	}
	other := queueJob(t, l, "81", 2, EstimateHistory, 0)
	if standing, _ := knock(t, l, other, s); standing != StandingHolding {
		t.Fatal("a job that admits itself, not yet in the queue, was counted against the budget")
	}
	l.End(other)
	// The waiter's own liveness lease is not counted against it.
	if _, err := l.ClaimImmediate(&LeaseRequest{Pool: jobPool("79"), Owner: "job 79", JobID: "79"}); err != nil {
		t.Fatal(err)
	}
	l.End(waiter)
	admitNow(t, l, "79", 2, EstimateHistory, s)
}

// Forty copies of new work queue before any has been measured. Once the
// first has run, the ones still waiting take its cost in place of the
// default, and are no longer held as jobs with no history.
func TestAQueuedJobTakesAFreshEstimateWhenItsWorkHasBeenMeasured(t *testing.T) {
	l := testLedger(t, newFakeClock())
	s := budget(16)
	admitNow(t, l, "1", 4, EstimateDefault, s)
	admitNow(t, l, "2", 4, EstimateDefault, s)
	third := queueJob(t, l, "3", 4, EstimateDefault, 0)
	if got := mustWait(t, l, third, s); !strings.Contains(got, "no history") {
		t.Fatalf("reason = %q, want the limit on jobs with no history", got)
	}
	measured := coreGrant{Cores: 2.5, Source: EstimateHistory, Basis: "highest of 1 run of this command"}
	standing, grant, err := l.tryAdmitCores(third, s, loadSignal{}, &measured)
	if err != nil {
		t.Fatal(err)
	}
	if standing != StandingHolding || grant.Cores != 2.5 || grant.Source != EstimateHistory {
		t.Fatalf("with a fresh estimate: standing %d, grant %+v; want admitted on 2.5 cores from history", standing, grant)
	}
	if adm, _ := l.JobAdmission("3"); adm == nil || adm.Cores != 2.5 || adm.Source != EstimateHistory {
		t.Fatalf("JobAdmission(3) = %+v, want the fresh estimate", adm)
	}
}

// queueChild queues a job started from inside job parent.
func queueChild(t *testing.T, l *Ledger, job, parent string, cores float64) int64 {
	t.Helper()
	id, err := l.Enqueue(&LeaseRequest{
		Pool: coresPoolName, Owner: "job " + job, JobID: job,
		Grant: coreGrant{Cores: cores, Source: EstimateHistory, Parent: parent}.text(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// A job inside a running job is charged against that job's reservation:
// it does not queue behind other jobs (the parent may be waiting for it),
// and no more of them run than the parent's reservation holds.
func TestAJobInsideARunningJobIsChargedToItsParent(t *testing.T) {
	l := testLedger(t, newFakeClock())
	s := budget(4)
	parent := admitNow(t, l, "1", 2, EstimateHistory, s)
	admitNow(t, l, "2", 2, EstimateHistory, s) // the rest of the budget
	// Another job waits for cores; the parent's children do not wait behind it.
	queued := queueJob(t, l, "3", 2, EstimateHistory, 0)
	mustWait(t, l, queued, s)

	one := queueChild(t, l, "11", "1", 1)
	two := queueChild(t, l, "12", "1", 1)
	three := queueChild(t, l, "13", "1", 1)
	for _, id := range []int64{one, two} {
		if standing, grant := knock(t, l, id, s); standing != StandingHolding || !grant.OnParent || grant.Forced {
			t.Fatalf("a child that fits its parent's 2 cores: standing %d, grant %+v; want admitted on the parent", standing, grant)
		}
	}
	got := mustWait(t, l, three, s)
	if want := "waiting for room in job 1's reservation of 2 cores: 2 of it in use by jobs 11, 12"; got != want {
		t.Fatalf("reason = %q, want %q", got, want)
	}
	// The queue's own jobs are still counted as before: the children added nothing.
	if got := mustWait(t, l, queued, s); !strings.HasPrefix(got, "waiting for 2 cores; 4 of 4 in use by jobs 1, 2") {
		t.Fatalf("with two children running inside job 1, another job waits with %q", got)
	}
	// A child bigger than its parent's reservation still runs, alone: the
	// parent may be waiting for it.
	big := queueChild(t, l, "14", "1", 9)
	l.End(one)
	l.End(two)
	if standing, _ := knock(t, l, three, s); standing != StandingHolding {
		t.Fatal("a child was not admitted when the parent's reservation had room again")
	}
	l.End(three)
	if standing, grant := knock(t, l, big, s); standing != StandingHolding || !grant.OnParent {
		t.Fatalf("a child bigger than its parent's reservation, alone: standing %d, grant %+v; want admitted", standing, grant)
	}
	_ = parent
}

// When the parent has gone and its child runs on, the child is charged
// as a job of its own: the budget cannot be outrun by fanning out and
// exiting.
func TestAChildIsChargedForItselfOnceItsParentHasEnded(t *testing.T) {
	l := testLedger(t, newFakeClock())
	s := budget(4)
	parent := admitNow(t, l, "1", 1, EstimateHistory, s)
	child := queueChild(t, l, "2", "1", 3)
	if standing, grant := knock(t, l, child, s); standing != StandingHolding || !grant.OnParent {
		t.Fatalf("child: standing %d, grant %+v", standing, grant)
	}
	// While the parent is there, the child's 3 cores are inside its 1.
	other := queueJob(t, l, "3", 3, EstimateHistory, 0)
	if standing, _ := knock(t, l, other, s); standing != StandingHolding {
		t.Fatal("a job that fits beside the parent's reservation was held")
	}
	l.End(other)
	if err := l.End(parent); err != nil {
		t.Fatal(err)
	}
	next := queueJob(t, l, "4", 2, EstimateHistory, 0)
	if got, want := mustWait(t, l, next, s), "waiting for 2 cores; 3 of 4 in use by job 2"; got != want {
		t.Fatalf("after the parent ended, a job waits with %q, want %q: the child runs on and must be counted", got, want)
	}
}

// A child whose parent holds no reservation (a parent from before
// admission, or one that gave its reservation up) is a job of its own.
func TestAChildOfAJobWithNoReservationIsAJobOfItsOwn(t *testing.T) {
	l := testLedger(t, newFakeClock())
	s := budget(2)
	admitNow(t, l, "1", 2, EstimateHistory, s)
	child := queueChild(t, l, "2", "99", 1)
	if got := mustWait(t, l, child, s); !strings.HasPrefix(got, "waiting for 1 core; 2 of 2 in use") {
		t.Fatalf("reason = %q", got)
	}
}

// Brake and busy are what loadmon really says: memory critical stops
// everything; CPU busy (or memory warn) holds jobs of unknown cost and not
// jobs with history that fit.
func TestLoadmonsRealStatesBrakeAndHold(t *testing.T) {
	l := testLedger(t, newFakeClock())
	s := budget(16)
	busy := loadSignal{Busy: "loadmon reports the CPU as busy"}
	unknown := queueJob(t, l, "1", 4, EstimateDefault, 0)
	known := queueJob(t, l, "2", 4, EstimateHistory, 0)
	standing, grant, err := l.tryAdmitCores(unknown, s, busy, nil)
	if err != nil || standing != StandingWaiting || !strings.Contains(grant.Reason, "loadmon reports the CPU as busy") {
		t.Fatalf("a job of unknown cost while the CPU is busy: standing %d, %+v, %v; want held with the reason", standing, grant, err)
	}
	// It does not hold up the job behind it, which has history and fits.
	if standing, _, _ := l.tryAdmitCores(known, s, busy, nil); standing != StandingHolding {
		t.Fatal("a job with history that fits was held by a busy CPU")
	}
	// Memory critical holds the lot.
	crit := loadSignal{Brake: "loadmon reports memory pressure as critical"}
	other := queueJob(t, l, "3", 1, EstimateHistory, 0)
	if standing, _, _ := l.tryAdmitCores(other, s, crit, nil); standing != StandingWaiting {
		t.Fatal("a job was admitted while memory was critical")
	}
}

// A job whose cost history cannot be read is held, with the reason, and
// admitted when it can; held for ever it would freeze the queue, so after
// the stall interval it is admitted on the default.
func TestAJobWhoseHistoryCannotBeReadIsHeldNotRunUnreserved(t *testing.T) {
	clock := newFakeClock()
	l := testLedger(t, clock)
	s := budget(16)
	id, err := l.Enqueue(&LeaseRequest{Pool: coresPoolName, Owner: "job 1", JobID: "1",
		Grant: coreGrant{Cores: 4, Source: EstimateDefault, Hold: "the cost history cannot be read (disk I/O error); retrying"}.text()})
	if err != nil {
		t.Fatal(err)
	}
	if got := mustWait(t, l, id, s); got != "waiting: the cost history cannot be read (disk I/O error); retrying" {
		t.Fatalf("reason = %q", got)
	}
	fresh := coreGrant{Cores: 2, Source: EstimateHistory, Basis: "highest of 1 run of this command"}
	if standing, grant, _ := l.tryAdmitCores(id, s, loadSignal{}, &fresh); standing != StandingHolding || grant.Cores != 2 || grant.Hold != "" {
		t.Fatalf("once the history could be read: standing %d, %+v", standing, grant)
	}
	// And a hold that never lifts does not last for ever.
	stuck, err := l.Enqueue(&LeaseRequest{Pool: coresPoolName, Owner: "job 2", JobID: "2",
		Grant: coreGrant{Cores: 4, Source: EstimateDefault, Hold: "the cost history cannot be read; retrying"}.text()})
	if err != nil {
		t.Fatal(err)
	}
	if standing, _ := keepFor(t, l, clock, admissionStallAfter+time.Minute, s, stuck, id); standing != StandingHolding {
		t.Fatal("a job held for its unreadable history was never admitted")
	}
}

// The escape for a failing ledger: nothing for a long while; then one job
// at a time, loudly; and the next waits until that job has gone.
func TestAFailingLedgerLetsOneJobAtATimeRunAfterAWhile(t *testing.T) {
	now := time.Now()
	lock := filepath.Join(t.TempDir(), "escape.lock")
	var log1, log2 strings.Builder
	mk := func(job string, log *strings.Builder) *errorEscape {
		return &errorEscape{job: job, after: 5 * time.Minute, lockPath: lock, now: func() time.Time { return now }, lock: tryLockFile, log: log}
	}
	a, b := mk("1", &log1), mk("2", &log2)
	boom := errors.New("database disk image is malformed")
	if a.failing(boom) || b.failing(boom) {
		t.Fatal("a job ran unreserved at the first failure")
	}
	if !strings.Contains(log1.String(), "held in the queue") || !strings.Contains(log1.String(), "malformed") {
		t.Fatalf("the failure was not reported in the job's log: %q", log1.String())
	}
	now = now.Add(4 * time.Minute)
	if a.failing(boom) {
		t.Fatal("a job ran unreserved before the escape interval")
	}
	now = now.Add(2 * time.Minute)
	if !a.failing(boom) {
		t.Fatal("no job was let run after the ledger had failed for longer than the interval")
	}
	if !strings.Contains(log1.String(), "WARNING: job 1 runs WITHOUT a reservation") {
		t.Fatalf("running unreserved was not loud: %q", log1.String())
	}
	if b.failing(boom) {
		t.Fatal("a second job ran unreserved while the first did: want one at a time")
	}
	a.release()
	if !b.failing(boom) {
		t.Fatal("the second job was not let run once the first had gone")
	}
	// A ledger that answers resets the clock.
	c := mk("3", &log1)
	c.failing(boom)
	c.healthy()
	now = now.Add(time.Hour)
	if c.failing(boom) {
		t.Fatal("an answered ledger did not reset the failure clock")
	}
}

// Declaring both cores and a percentage reserves for the larger.
func TestMixedDeclarationsReserveTheLarger(t *testing.T) {
	for _, c := range []struct {
		needs CapacityNeeds
		want  float64
	}{
		{CapacityNeeds{CPUCores: 1, CPUPct: 75}, 12},
		{CapacityNeeds{CPUCores: 14, CPUPct: 50}, 14},
		{CapacityNeeds{CPUCores: 3}, 3},
		{CapacityNeeds{CPUPct: 25}, 4},
		{CapacityNeeds{}, 0},
	} {
		if got := declaredCores(c.needs, 16); got != c.want {
			t.Errorf("declaredCores(%+v, 16) = %g, want %g", c.needs, got, c.want)
		}
	}
}

// Declarations are read from the cvfile without evaluating it.
func TestDeclarationsAreReadFromTheCvfileWithoutRunningIt(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "ran")
	main := "x = $[shell touch " + marker + "]\ninclude sub.cv\n\n!light:\n    true\n\n!heavy [needs: cpu=3]: light\n    true\n\n!viainclude: helper\n    true\n\n!pct [needs: cpu=50%]:\n    true\n"
	sub := "!helper [needs: cpu=7]:\n    true\n"
	if err := os.WriteFile(filepath.Join(dir, "cvfile"), []byte(main), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sub.cv"), []byte(sub), 0o644); err != nil {
		t.Fatal(err)
	}
	read := func(targets ...string) CapacityNeeds {
		return DeclaredNeedsFromFile(filepath.Join(dir, "cvfile"), targets)
	}
	if got := read("light"); got != (CapacityNeeds{}) {
		t.Errorf("light declares %+v, want nothing", got)
	}
	if got := read("heavy"); got.CPUCores != 3 {
		t.Errorf("heavy declares %+v, want 3 cores", got)
	}
	if got := read("viainclude"); got.CPUCores != 7 {
		t.Errorf("viainclude (through an included file's rule) declares %+v, want 7 cores", got)
	}
	if got := read("pct"); got.CPUPct != 50 {
		t.Errorf("pct declares %+v, want 50%%", got)
	}
	if got := read("nosuchtarget"); got.CPUCores != 7 {
		t.Errorf("an unknown target declares %+v, want the largest in the file, 7 cores", got)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("reading the declarations ran the cvfile's $[shell …]")
	}
}

func TestABrakeHoldsNewJobsUntilItLifts(t *testing.T) {
	l := testLedger(t, newFakeClock())
	s := budget(8)
	id := queueJob(t, l, "1", 1, EstimateHistory, 0)
	standing, grant, err := l.tryAdmitCores(id, s, loadSignal{Brake: "loadmon reports memory pressure as critical"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if standing != StandingWaiting || grant.Reason != "waiting: loadmon reports memory pressure as critical" {
		t.Fatalf("with the brake on: standing %d, reason %q", standing, grant.Reason)
	}
	if standing, _ := knock(t, l, id, s); standing != StandingHolding {
		t.Fatal("not admitted once the brake lifted")
	}
}

func TestAnEstimateComesFromADeclarationThenHistoryThenTheDefault(t *testing.T) {
	l := testLedger(t, newFakeClock())
	s := budget(16)
	key := jobKey{Repo: "/repo", Command: "gate", Label: "nightly"}
	estimate := func(key jobKey, declared float64) coreGrant {
		t.Helper()
		g, err := l.estimateJob(key, declared, s)
		if err != nil {
			t.Fatal(err)
		}
		return g
	}
	record := func(key jobKey, cpu, run time.Duration) {
		t.Helper()
		if err := l.recordJobCost(&jobCost{JobID: "1", Key: key, Run: run, CPU: cpu}); err != nil {
			t.Fatal(err)
		}
	}

	if g := estimate(key, 0); g.Source != EstimateDefault || g.Cores != defaultJobCores {
		t.Fatalf("with nothing known: %+v, want the default of %g cores", g, defaultJobCores)
	}

	// Another command in the repository has run: its cost is the prior.
	other := jobKey{Repo: "/repo", Command: "lint"}
	record(other, 30*time.Second, 60*time.Second)
	if g := estimate(key, 0); g.Source != EstimateHistory || g.Cores != 0.5 || !strings.Contains(g.Basis, "has not run before") {
		t.Fatalf("with only another command's run: %+v, want 0.5 cores from the repository's history", g)
	}

	// A run with the same label counts before the repository's.
	record(jobKey{Repo: "/repo", Command: "sh /tmp/x1.sh", Label: "nightly"}, 120*time.Second, 60*time.Second)
	if g := estimate(key, 0); g.Cores != 2 || !strings.Contains(g.Basis, "with this label") {
		t.Fatalf("with a run of the same label: %+v, want 2 cores from it", g)
	}

	// The command's own runs count first, and the highest of them: a run
	// starved by a loaded machine measures low.
	record(key, 300*time.Second, 100*time.Second)
	record(key, 100*time.Second, 100*time.Second)
	if g := estimate(key, 0); g.Cores != 3 || g.Basis != "highest of 2 runs of this command" {
		t.Fatalf("with two runs of the command: %+v, want 3 cores, the higher", g)
	}
	// The same command elsewhere is other work.
	if g := estimate(jobKey{Repo: "/elsewhere", Command: "gate"}, 0); g.Source != EstimateDefault {
		t.Fatalf("the same command in another repository: %+v, want the default", g)
	}

	// A declaration overrides what was measured.
	if g := estimate(key, 6); g.Source != EstimateDeclared || g.Cores != 6 {
		t.Fatalf("with a declaration: %+v, want 6 cores, declared", g)
	}

	// No estimate is nothing, and none from history is more than the machine.
	idle := jobKey{Repo: "/idle", Command: "watch"}
	record(idle, time.Second, time.Hour)
	if g := estimate(idle, 0); g.Cores != minJobCores {
		t.Fatalf("a job that only waited: %+v, want the floor of %g", g, minJobCores)
	}
	wide := jobKey{Repo: "/wide", Command: "build"}
	record(wide, 400*time.Second, 10*time.Second)
	if g := estimate(wide, 0); g.Cores != 16 {
		t.Fatalf("a job measured at 40 cores: %+v, want the budget of 16", g)
	}
	// A burst of a few milliseconds is not many cores.
	quick := jobKey{Repo: "/quick", Command: "true"}
	record(quick, 40*time.Millisecond, 10*time.Millisecond)
	if g := estimate(quick, 0); g.Cores != minJobCores {
		t.Fatalf("a job that ran 10 ms: %+v, want the floor", g)
	}
}

// A cv from before admission must still be able to open the ledger after
// this cv has: it may be the process of a job that is running through the
// upgrade. The cost table is therefore added without a new schema version.
func TestTheCostTableIsAddedWithoutANewSchemaVersion(t *testing.T) {
	const versionBeforeAdmission = 9
	if ledgerSchemaVersion != versionBeforeAdmission {
		t.Skipf("the schema has moved on to version %d for another reason", ledgerSchemaVersion)
	}
	path := filepath.Join(t.TempDir(), "ledger.db")
	clock := newFakeClock()
	l, err := openLedger(path, clock)
	if err != nil {
		t.Fatal(err)
	}
	// What a ledger made by the cv before admission looks like.
	if _, err := l.db.Exec(`DROP TABLE job_cost`); err != nil {
		t.Fatal(err)
	}
	l.Close()

	l, err = openLedger(path, clock)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if err := l.recordJobCost(&jobCost{JobID: "1", Key: jobKey{Repo: "/r", Command: "c"}, Run: time.Second, CPU: time.Second}); err != nil {
		t.Fatalf("recording a cost in a ledger made before admission: %v", err)
	}
	var version int
	if err := l.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != versionBeforeAdmission {
		t.Fatalf("user_version = %d, want %d: an older cv refuses a ledger with a version it does not know", version, versionBeforeAdmission)
	}
}

func TestAdmissionSettingsFile(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CV_CONFIG_HOME", dir)
	write := func(content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, admissionFileName), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Remove(filepath.Join(dir, admissionFileName)); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	s, err := LoadAdmissionSettings()
	if err != nil || *s != *defaultAdmissionSettings() {
		t.Fatalf("with no file: %+v, %v; want the defaults", s, err)
	}
	write("cores: 12   # leave four for the editor\n")
	if s, err = LoadAdmissionSettings(); err != nil || s.Cores != 12 || s.DefaultCores != defaultJobCores || s.UnknownJobs != unknownJobsAtOnce {
		t.Fatalf("with cores: 12: %+v, %v", s, err)
	}
	write("cores: 24.5\ndefault_cores: 2\nunknown_jobs: 3\n")
	if s, err = LoadAdmissionSettings(); err != nil || *s != (AdmissionSettings{Cores: 24.5, DefaultCores: 2, UnknownJobs: 3}) {
		t.Fatalf("with all three: %+v, %v", s, err)
	}
	for _, bad := range []string{"cores: 0\n", "cores: many\n", "corse: 16\n", "unknown_jobs: 1.5\n", "cores\n"} {
		write(bad)
		s, err := LoadAdmissionSettings()
		if err == nil || !strings.Contains(err.Error(), admissionFileName+":1") {
			t.Errorf("%q: error %v, want one naming the file and line", bad, err)
		}
		if *s != *defaultAdmissionSettings() {
			t.Errorf("%q: settings %+v, want the defaults beside the error", bad, s)
		}
	}
}

// Every thread works in its own worktree, so a job's history is keyed by
// its repository, not by the directory it ran in.
func TestAJobsKeyIsTheSameInEveryWorktreeOfItsRepository(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	tree := filepath.Join(root, "tree")
	git := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=test", "-c", "user.email=test@example.invalid"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	if err := os.MkdirAll(filepath.Join(repo, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "sub", "cvfile"), []byte("!t:\n    true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(repo, "init", "-q")
	git(repo, "add", ".")
	git(repo, "commit", "-q", "-m", "one")
	git(repo, "worktree", "add", "-q", tree)

	main := jobKeyOf(&Job{Dir: repo, Args: []string{"-C", "sub", "-j", "4", "t", "mode=fast"}, Label: "gate"})
	other := jobKeyOf(&Job{Dir: filepath.Join(tree, "sub"), Args: []string{"t", "mode=fast"}, Label: "gate"})
	if main != other {
		t.Fatalf("the same target from two worktrees has keys\n%+v\n%+v", main, other)
	}
	if !strings.HasSuffix(main.Repo, filepath.Join("repo", "sub")) || main.Command != commandKey([]string{"t", "mode=fast"}) {
		t.Fatalf("key = %+v, want the main repository's sub directory and the target with its variables", main)
	}
	// Another directory of the repository, another cvfile and another
	// command are each other work.
	for _, job := range []*Job{
		{Dir: repo, Args: []string{"t", "mode=fast"}},
		{Dir: filepath.Join(repo, "sub"), Args: []string{"-f", "other.cv", "t", "mode=fast"}},
		{Dir: filepath.Join(repo, "sub"), Args: []string{"--", "make", "t"}},
	} {
		if k := jobKeyOf(job); k.Repo == main.Repo && k.Command == main.Command {
			t.Errorf("job %+v has the key of a different job: %+v", job, k)
		}
	}
	// Outside a repository the directory stands for itself.
	if k := jobKeyOf(&Job{Dir: root, Args: []string{"--", "true"}}); k.Repo != root {
		t.Errorf("outside a repository the key's place is %q, want %q", k.Repo, root)
	}
}

// The MCP view of a queued job: its state, what it waits for, and that
// its one launch is queued, not running.
func TestMCPShowsAQueuedJobAndWhatItWaitsFor(t *testing.T) {
	cv := buildCV(t)
	t.Setenv("CV_STATE_HOME", t.TempDir())
	config := t.TempDir()
	t.Setenv("CV_CONFIG_HOME", config)
	if err := os.WriteFile(filepath.Join(config, admissionFileName), []byte("cores: 1\ndefault_cores: 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	start := func(dir string, args ...string) *Job {
		t.Helper()
		job, cmd, _, err := startJobProcess(&StartJobArgs{Exe: cv, Dir: dir, Args: args, Env: os.Environ(), Submission: NewSubmissionKey()})
		if err != nil {
			t.Fatal(err)
		}
		go cmd.Wait()
		return job
	}
	state := func(id string) JobState {
		st, err := jobStatusOf(id, false)
		if err != nil {
			t.Fatal(err)
		}
		return st.State
	}
	gate := filepath.Join(work, "go")
	holder := start(work, "--", "sh", "-c", "touch started; while [ ! -e go ]; do sleep 0.05; done")
	t.Cleanup(func() { os.WriteFile(gate, nil, 0o644); WaitJob(cv, holder.ID) })
	deadline := time.Now().Add(30 * time.Second)
	for !fileExists(filepath.Join(work, "started")) {
		if time.Now().After(deadline) {
			t.Fatal("the first job never started")
		}
		time.Sleep(20 * time.Millisecond)
	}
	queued := start(t.TempDir(), "--", "true")
	t.Cleanup(func() { WaitJob(cv, queued.ID) })
	for state(queued.ID) != JobQueued {
		if time.Now().After(deadline) {
			t.Fatalf("the second job is %s, never queued", state(queued.ID))
		}
		time.Sleep(20 * time.Millisecond)
	}

	cs := mcpSession(t)
	var list jobsOutput
	callTool(t, cs, "cv_jobs", map[string]any{"states": []string{"queued"}}, &list)
	if len(list.Jobs) != 1 || list.Jobs[0].ID != queued.ID {
		t.Fatalf("cv_jobs states=[queued] = %+v, want job %s alone", list.Jobs, queued.ID)
	}
	j := list.Jobs[0]
	want := "waiting for 1 core; 1 of 1 in use by job " + holder.ID
	if j.State != "queued" || j.Queued == nil || j.Queued.Reason != want || j.NeedsAttention {
		t.Fatalf("cv_jobs shows %+v (queued %+v); want state queued, reason %q, needing no attention", j, j.Queued, want)
	}
	if !strings.HasPrefix(j.Estimate, "1 core (default") {
		t.Fatalf("estimate = %q, want 1 core from the default", j.Estimate)
	}
	var what jobOutput
	callTool(t, cs, "cv_job", map[string]any{"id": queued.ID}, &what)
	if what.Job.State != "queued" || what.Job.Queued == nil || what.Job.Queued.Reason != want ||
		len(what.History) != 1 || what.History[0].Outcome != "queued" {
		t.Fatalf("cv_job = %+v, history %+v; want queued with the reason, its one launch queued", what.Job, what.History)
	}

	if err := os.WriteFile(gate, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	done := make(chan *JobStatus, 1)
	go func() {
		st, _ := WaitJob(cv, queued.ID)
		done <- st
	}()
	select {
	case st := <-done:
		if st == nil || st.State != JobDone {
			t.Fatalf("the queued job ended %+v, want done", st)
		}
	case <-ctx.Done():
		t.Fatal("the queued job did not run once the first had ended")
	}
	var after jobOutput
	callTool(t, cs, "cv_job", map[string]any{"id": queued.ID}, &after)
	if after.Job.State != "done" || after.Job.Queued != nil {
		t.Fatalf("after it ran, cv_job = %+v; want done, no longer queued", after.Job)
	}
}

// More than 64 admissions out of arrival order, and then the queue's
// stall rule fires for the oldest waiter: it is one forced admission per
// interval for the whole machine, not one per waiter that the last 64
// rows happen not to show.
func TestTheStallEscapeAdmitsOneJobPerIntervalWhateverTheAdmissionOrder(t *testing.T) {
	clock := newFakeClock()
	l := testLedger(t, clock)
	s := budget(4)
	old := queueJob(t, l, "old", 4, EstimateHistory, 0)
	next := queueJob(t, l, "next", 4, EstimateHistory, 0)
	// Seventy later arrivals of higher priority, each tiny, are admitted
	// ahead of the two waiters above.
	var keep []int64
	for i := range 70 {
		id := queueJob(t, l, fmt.Sprintf("small-%d", i), 0.05, EstimateHistory, 5)
		if standing, grant := knock(t, l, id, s); standing != StandingHolding {
			t.Fatalf("small job %d: %s", i, grant.Reason)
		}
		keep = append(keep, id)
	}
	if standing, _ := keepFor(t, l, clock, admissionStallAfter+time.Minute, s, old, append(keep, next)...); standing != StandingHolding {
		t.Fatal("the oldest waiter was not forced in after the queue stalled")
	}
	if standing, grant := knock(t, l, next, s); standing != StandingWaiting {
		t.Fatalf("a second job was forced in at once (standing %d, %+v); want one forced admission per interval", standing, grant)
	}
	if standing, _ := keepFor(t, l, clock, admissionStallAfter-30*time.Second, s, next, append(keep, old)...); standing != StandingWaiting {
		t.Fatal("a second job was forced in before another interval had passed")
	}
	if standing, _ := keepFor(t, l, clock, time.Minute, s, next, append(keep, old)...); standing != StandingHolding {
		t.Fatal("the second waiter was never forced in after a full interval")
	}
}

// One slow run among the last ten does not set the estimate for the next
// ten: it is a high percentile (the 90th, nearest rank), not the maximum.
func TestOneOutlierRunDoesNotPinTheEstimate(t *testing.T) {
	l := testLedger(t, newFakeClock())
	s := budget(16)
	key := jobKey{Repo: "/repo", Command: "gate"}
	for i := range costHistoryRuns {
		cpu := time.Second * 100
		if i == 3 {
			cpu = time.Second * 800 // one run measured at 8 cores
		}
		if err := l.recordJobCost(&jobCost{JobID: "1", Key: key, Run: 100 * time.Second, CPU: cpu}); err != nil {
			t.Fatal(err)
		}
	}
	g, err := l.estimateJob(key, 0, s)
	if err != nil {
		t.Fatal(err)
	}
	if g.Cores != 1 || !strings.Contains(g.Basis, "90th percentile") {
		t.Fatalf("estimate = %+v, want 1 core from the 90th percentile of ten runs, not the outlier's 8", g)
	}
}

// Two commands whose arguments join to the same text are not the same work.
func TestCommandsWhoseArgumentsJoinAlikeHaveDifferentKeys(t *testing.T) {
	a := jobKeyOf(&Job{Dir: t.TempDir(), Args: []string{"--", "sh", "-c", "a b"}})
	b := jobKeyOf(&Job{Dir: a.Repo, Args: []string{"--", "sh", "-c", "a", "b"}})
	if a.Command == b.Command {
		t.Fatalf("`sh -c 'a b'` and `sh -c a b` share the key %q", a.Command)
	}
}
