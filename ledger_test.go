// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"database/sql"
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"
)

// fakeClock is a machine whose time the test moves by hand.
type fakeClock struct {
	up   time.Duration
	boot string
	wall time.Time
}

func (c *fakeClock) Uptime() time.Duration { return c.up }
func (c *fakeClock) BootID() string        { return c.boot }
func (c *fakeClock) Wall() time.Time       { return c.wall }

func newFakeClock() *fakeClock {
	return &fakeClock{up: time.Hour, boot: "boot-1", wall: time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)}
}

// testLedger opens a ledger on a fresh database, timed by clock. Pauses
// move the clock instead of taking real time.
func testLedger(t *testing.T, clock *fakeClock) *Ledger {
	t.Helper()
	l, err := openLedger(filepath.Join(t.TempDir(), "ledger.db"), clock)
	if err != nil {
		t.Fatal(err)
	}
	l.sleep = func(d time.Duration) { clock.up += d }
	t.Cleanup(func() { l.Close() })
	return l
}

func enqueue(t *testing.T, l *Ledger, pool string, priority int) int64 {
	t.Helper()
	id, err := l.Enqueue(&LeaseRequest{Pool: pool, Priority: priority, Owner: "test"})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func visit(t *testing.T, l *Ledger, id int64, size int) Standing {
	t.Helper()
	standing, err := l.TryAdmit(id, size)
	if err != nil {
		t.Fatal(err)
	}
	return standing
}

// hold joins a pool of size 1 and takes its slot.
func hold(t *testing.T, l *Ledger, pool string) int64 {
	t.Helper()
	id := enqueue(t, l, pool, 0)
	if got := visit(t, l, id, 1); got != StandingHolding {
		t.Fatalf("lease %d on free pool %q: standing %d, want holding", id, pool, got)
	}
	return id
}

func renew(t *testing.T, l *Ledger, clock *fakeClock, id int64) bool {
	t.Helper()
	held, _, err := l.Renew(id, clock.up+leaseTTL)
	if err != nil {
		t.Fatal(err)
	}
	return held
}

func holders(t *testing.T, l *Ledger, pool string) []int64 {
	t.Helper()
	ids, err := l.Holders(pool)
	if err != nil {
		t.Fatal(err)
	}
	return ids
}

func TestALeaseRenewedInTimeKeepsItsSlot(t *testing.T) {
	clock := newFakeClock()
	l := testLedger(t, clock)
	id := hold(t, l, "lab")

	// A renewal just inside the term is as good as an early one.
	clock.up += leaseTTL - time.Millisecond
	if !renew(t, l, clock, id) {
		t.Fatal("a renewal one millisecond before the expiry was refused")
	}
	clock.up += leaseTTL - time.Millisecond
	if got := holders(t, l, "lab"); !slices.Equal(got, []int64{id}) {
		t.Fatalf("holders = %v, want [%d]: the renewal did not give a full term", got, id)
	}
}

func TestALapsedLeaseIsNeverRenewed(t *testing.T) {
	clock := newFakeClock()
	l := testLedger(t, clock)
	first := hold(t, l, "lab")

	clock.up += leaseTTL // the expiry itself is already too late
	if got := holders(t, l, "lab"); len(got) != 0 {
		t.Fatalf("holders = %v after the expiry, want none", got)
	}
	if renew(t, l, clock, first) {
		t.Fatal("a lease was renewed after its expiry")
	}

	// The slot is free for someone else, and stays theirs when the first
	// owner comes back.
	second := hold(t, l, "lab")
	if renew(t, l, clock, first) {
		t.Fatal("a lapsed lease was renewed after its slot was taken")
	}
	if got := holders(t, l, "lab"); !slices.Equal(got, []int64{second}) {
		t.Fatalf("holders = %v, want [%d]", got, second)
	}
}

// 🎯T22: a holder that comes back late gets its slot back while nobody
// has taken it, and not once someone has.
func TestALateHolderReclaimsAnUntakenSlot(t *testing.T) {
	clock := newFakeClock()
	l := testLedger(t, clock)
	first := hold(t, l, "lab")

	clock.up += leaseTTL + time.Minute
	if renew(t, l, clock, first) {
		t.Fatal("a lease was renewed after its expiry")
	}
	held, expires, err := l.Reclaim(first, 1)
	if err != nil || !held {
		t.Fatalf("Reclaim of an untaken slot: held=%v err=%v, want held", held, err)
	}
	if want := clock.up + leaseTTL; expires != want {
		t.Fatalf("reclaimed expiry = %v, want a full term (%v)", expires, want)
	}
	if got := holders(t, l, "lab"); !slices.Equal(got, []int64{first}) {
		t.Fatalf("holders = %v, want [%d]", got, first)
	}
	if !renew(t, l, clock, first) {
		t.Fatal("a reclaimed lease could not be renewed")
	}

	// Lapse again, and this time a waiter takes the slot first.
	clock.up += leaseTTL
	second := hold(t, l, "lab")
	if held, _, err := l.Reclaim(first, 1); err != nil || held {
		t.Fatalf("Reclaim of a taken slot: held=%v err=%v, want not held", held, err)
	}
	if got := holders(t, l, "lab"); !slices.Equal(got, []int64{second}) {
		t.Fatalf("holders = %v, want [%d]", got, second)
	}
}

// A reclaim never takes a pool past its size: in a shared pool it fails
// while the other holders fill it, even though its own row was not ended.
func TestAReclaimRespectsThePoolSize(t *testing.T) {
	clock := newFakeClock()
	l := testLedger(t, clock)
	admit := func() int64 {
		t.Helper()
		id := enqueue(t, l, "shared", 0)
		if got := visit(t, l, id, 2); got != StandingHolding {
			t.Fatalf("lease %d: standing %d, want holding", id, got)
		}
		return id
	}
	late := admit()
	clock.up += leaseTTL
	a, b := admit(), admit()
	if held, _, err := l.Reclaim(late, 2); err != nil || held {
		t.Fatalf("Reclaim into a full pool: held=%v err=%v, want not held", held, err)
	}
	if err := l.End(a); err != nil {
		t.Fatal(err)
	}
	if held, _, err := l.Reclaim(late, 2); err != nil || !held {
		t.Fatalf("Reclaim once a slot was free: held=%v err=%v, want held", held, err)
	}
	if got := holders(t, l, "shared"); !slices.Equal(got, []int64{late, b}) {
		t.Fatalf("holders = %v, want [%d %d]", got, late, b)
	}
}

func TestSleepLapsesNothing(t *testing.T) {
	clock := newFakeClock()
	l := testLedger(t, clock)
	id := hold(t, l, "lab")

	// The machine sleeps overnight: the time of day moves, the uptime
	// clock does not.
	clock.wall = clock.wall.Add(9 * time.Hour)
	if got := holders(t, l, "lab"); !slices.Equal(got, []int64{id}) {
		t.Fatalf("holders = %v after sleep, want [%d]", got, id)
	}
	if !renew(t, l, clock, id) {
		t.Fatal("the lease could not be renewed after sleep")
	}
}

func TestARebootLapsesEverything(t *testing.T) {
	clock := newFakeClock()
	l := testLedger(t, clock)
	id := hold(t, l, "lab")

	// After a reboot the uptime clock starts again, so the old expiry
	// would look far in the future if the boot id did not say otherwise.
	clock.boot, clock.up = "boot-2", time.Second
	if got := holders(t, l, "lab"); len(got) != 0 {
		t.Fatalf("holders = %v after a reboot, want none", got)
	}
	if renew(t, l, clock, id) {
		t.Fatal("a lease from the previous boot was renewed")
	}
}

func TestHigherPriorityIsAdmittedFirst(t *testing.T) {
	clock := newFakeClock()
	l := testLedger(t, clock)
	holder := hold(t, l, "lab")
	low := enqueue(t, l, "lab", 0)
	high := enqueue(t, l, "lab", 5)

	if err := l.End(holder); err != nil {
		t.Fatal(err)
	}
	if got := visit(t, l, low, 1); got != StandingWaiting {
		t.Fatalf("the low-priority waiter took the slot ahead of a higher one (standing %d)", got)
	}
	if got := visit(t, l, high, 1); got != StandingHolding {
		t.Fatalf("the high-priority waiter was not admitted (standing %d)", got)
	}
}

func TestEqualPriorityIsFirstComeFirstServed(t *testing.T) {
	clock := newFakeClock()
	l := testLedger(t, clock)
	holder := hold(t, l, "lab")
	first := enqueue(t, l, "lab", 3)
	second := enqueue(t, l, "lab", 3)

	if err := l.End(holder); err != nil {
		t.Fatal(err)
	}
	if got := visit(t, l, second, 1); got != StandingWaiting {
		t.Fatalf("the later arrival took the slot (standing %d)", got)
	}
	if got := visit(t, l, first, 1); got != StandingHolding {
		t.Fatalf("the earlier arrival was not admitted (standing %d)", got)
	}
}

func TestWaitingRaisesAWaitersPriority(t *testing.T) {
	clock := newFakeClock()
	l := testLedger(t, clock)
	holder := hold(t, l, "lab")
	patient := enqueue(t, l, "lab", 0)

	// The low-priority waiter keeps turning up for three aging intervals.
	for waited := time.Duration(0); waited < 3*agingInterval; waited += leaseRenewAfter {
		clock.up += leaseRenewAfter
		if !renew(t, l, clock, holder) {
			t.Fatal("the holder lost its lease")
		}
		if got := visit(t, l, patient, 1); got != StandingWaiting {
			t.Fatalf("the waiter's standing is %d while the pool is full", got)
		}
	}
	// A newcomer two levels above where the patient waiter started.
	newcomer := enqueue(t, l, "lab", 2)

	if err := l.End(holder); err != nil {
		t.Fatal(err)
	}
	if got := visit(t, l, newcomer, 1); got != StandingWaiting {
		t.Fatalf("a newcomer overtook a waiter that had aged past it (standing %d)", got)
	}
	if got := visit(t, l, patient, 1); got != StandingHolding {
		t.Fatalf("the aged waiter was not admitted (standing %d)", got)
	}
}

func TestADeadWaiterStopsBlockingTheQueue(t *testing.T) {
	clock := newFakeClock()
	l := testLedger(t, clock)
	holder := hold(t, l, "lab")
	enqueue(t, l, "lab", 9) // first in line, and never seen again
	alive := enqueue(t, l, "lab", 0)

	if err := l.End(holder); err != nil {
		t.Fatal(err)
	}
	if got := visit(t, l, alive, 1); got != StandingWaiting {
		t.Fatalf("a waiter was admitted past one that was still in its term (standing %d)", got)
	}
	// The live waiter keeps visiting; the dead one's lease runs out.
	for waited := time.Duration(0); waited < leaseTTL; waited += leaseRenewAfter {
		clock.up += leaseRenewAfter
		visit(t, l, alive, 1)
	}
	if got := visit(t, l, alive, 1); got != StandingHolding {
		t.Fatalf("a dead waiter still blocked the queue after a full term (standing %d)", got)
	}
}

func TestAWaiterThatStaysAwayTooLongLosesItsPlace(t *testing.T) {
	clock := newFakeClock()
	l := testLedger(t, clock)
	hold(t, l, "lab")
	waiter := enqueue(t, l, "lab", 0)

	clock.up += leaseTTL
	if got := visit(t, l, waiter, 1); got != StandingLapsed {
		t.Fatalf("standing = %d after a full term away, want lapsed", got)
	}
}

func leaseColumn(t *testing.T, l *Ledger, id int64, column string) sql.NullString {
	t.Helper()
	// column is one of the fixed names the tests below pass.
	var v sql.NullString
	if err := l.db.QueryRow("SELECT "+column+" FROM lease WHERE id = ?", id).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestAWaitersLeaseIsRenewedOnlyOnceItIsDue(t *testing.T) {
	clock := newFakeClock()
	l := testLedger(t, clock)
	hold(t, l, "lab")
	waiter := enqueue(t, l, "lab", 0)
	taken := leaseColumn(t, l, waiter, "expires_up_ms")

	clock.up += leaseRenewAfter - time.Millisecond
	visit(t, l, waiter, 1)
	if got := leaseColumn(t, l, waiter, "expires_up_ms"); got != taken {
		t.Fatalf("the lease was renewed before it was due: expiry %s became %s", taken.String, got.String)
	}
	clock.up += time.Millisecond
	visit(t, l, waiter, 1)
	want := fmt.Sprint((clock.up + leaseTTL).Milliseconds())
	if got := leaseColumn(t, l, waiter, "expires_up_ms"); got.String != want {
		t.Fatalf("expiry = %s once renewal was due, want %s", got.String, want)
	}
}

func TestEndingALeaseRecordsHowItEnded(t *testing.T) {
	clock := newFakeClock()
	l := testLedger(t, clock)

	released := hold(t, l, "lab")
	if err := l.End(released); err != nil {
		t.Fatal(err)
	}
	if got := leaseColumn(t, l, released, "end_reason"); got.String != endReleased {
		t.Fatalf("end_reason = %q for a lease given back in time, want %q", got.String, endReleased)
	}

	late := hold(t, l, "lab")
	clock.up += leaseTTL
	if err := l.End(late); err != nil {
		t.Fatal(err)
	}
	if got := leaseColumn(t, l, late, "end_reason"); got.String != endLapsed {
		t.Fatalf("end_reason = %q for a lease given back after its expiry, want %q", got.String, endLapsed)
	}

	// Ending again changes nothing and is not an error.
	before := leaseColumn(t, l, released, "ended_at")
	clock.wall = clock.wall.Add(time.Minute)
	if err := l.End(released); err != nil {
		t.Fatal(err)
	}
	if got := leaseColumn(t, l, released, "ended_at"); got != before {
		t.Fatalf("ending a lease twice moved its end from %s to %s", before.String, got.String)
	}
}

func TestTheDatabaseRefusesToLoseHistory(t *testing.T) {
	clock := newFakeClock()
	l := testLedger(t, clock)
	ended := hold(t, l, "lab")
	if err := l.End(ended); err != nil {
		t.Fatal(err)
	}
	holding := hold(t, l, "lab")

	for _, forbidden := range []struct {
		what, statement string
		id              int64
	}{
		{"deleting a lease", `DELETE FROM lease WHERE id = ?`, ended},
		{"deleting a live lease", `DELETE FROM lease WHERE id = ?`, holding},
		{"reviving an ended lease", `UPDATE lease SET ended_at = NULL, end_reason = NULL WHERE id = ?`, ended},
		{"extending an ended lease", `UPDATE lease SET expires_up_ms = expires_up_ms + 1 WHERE id = ?`, ended},
		{"sending a holder back to the queue", `UPDATE lease SET state = 'waiting', admitted_at = NULL WHERE id = ?`, holding},
	} {
		if _, err := l.db.Exec(forbidden.statement, forbidden.id); err == nil {
			t.Errorf("%s succeeded; the schema should refuse it", forbidden.what)
		}
	}
}

// blockLedger takes the database's write lock on a second connection and
// returns a function that lets it go.
func blockLedger(t *testing.T, l *Ledger) (unblock func()) {
	t.Helper()
	var path string
	var seq int
	if err := l.db.QueryRow("SELECT seq, file FROM pragma_database_list WHERE name = 'main'").Scan(&seq, &path); err != nil {
		t.Fatal(err)
	}
	other, err := sql.Open(ledgerDriver, path+"?_txlock=immediate")
	if err != nil {
		t.Fatal(err)
	}
	tx, err := other.Begin()
	if err != nil {
		t.Fatal(err)
	}
	released := false
	unblock = func() {
		if !released {
			released = true
			tx.Rollback()
			other.Close()
		}
	}
	t.Cleanup(unblock)
	return unblock
}

func TestABusyDatabaseIsRetriedWithDoublingPausesUntilTheExpiry(t *testing.T) {
	clock := newFakeClock()
	l := testLedger(t, clock)
	id := hold(t, l, "lab")
	blockLedger(t, l)

	// With the random draw pinned to one half, each pause is half its
	// ceiling, which makes the ceilings visible.
	l.rand = func() float64 { return 0.5 }
	var pauses []time.Duration
	l.sleep = func(d time.Duration) {
		pauses = append(pauses, d)
		clock.up += d
	}
	start := clock.up
	deadline := start + leaseTTL - leaseRenewAfter

	if _, _, err := l.Renew(id, deadline); err == nil {
		t.Fatal("renewal succeeded while another connection held the database")
	}
	if clock.up > deadline {
		t.Fatalf("the retries slept %v past the expiry", clock.up-deadline)
	}
	if len(pauses) < 10 {
		t.Fatalf("only %d retries in %v", len(pauses), deadline-start)
	}
	ceiling := backoffStart
	for i, pause := range pauses[:len(pauses)-1] { // the last pause is cut short
		if pause != ceiling/2 {
			t.Fatalf("pause %d = %v, want %v (half a ceiling of %v)", i, pause, ceiling/2, ceiling)
		}
		if ceiling *= 2; ceiling > backoffCap {
			ceiling = backoffCap
		}
	}
	if last := pauses[len(pauses)-1]; last > ceiling/2 {
		t.Fatalf("the last pause was %v, longer than the %v before it", last, ceiling/2)
	}
	if got, want := clock.up, deadline-finalAttemptMargin; got != want {
		t.Fatalf("the last attempt was made at %v, want %v: just inside the expiry", got-start, want-start)
	}
}

func TestRetryPausesAreRandom(t *testing.T) {
	clock := newFakeClock()
	l := testLedger(t, clock)
	id := hold(t, l, "lab")
	blockLedger(t, l)

	draws := rand.New(rand.NewPCG(1, 2))
	l.rand = draws.Float64
	var pauses []time.Duration
	l.sleep = func(d time.Duration) {
		pauses = append(pauses, d)
		clock.up += d
	}
	if _, _, err := l.Renew(id, clock.up+leaseTTL-leaseRenewAfter); err == nil {
		t.Fatal("renewal succeeded while another connection held the database")
	}

	ceiling := backoffStart
	distinct := map[time.Duration]bool{}
	for i, pause := range pauses {
		if pause < 0 || pause > ceiling {
			t.Fatalf("pause %d = %v, outside [0, %v]", i, pause, ceiling)
		}
		distinct[pause] = true
		if ceiling *= 2; ceiling > backoffCap {
			ceiling = backoffCap
		}
	}
	if len(distinct) < len(pauses)/2 {
		t.Fatalf("%d pauses took only %d distinct values: %v", len(pauses), len(distinct), pauses)
	}
}

func TestARetrySucceedsOnceTheDatabaseIsFree(t *testing.T) {
	clock := newFakeClock()
	l := testLedger(t, clock)
	id := hold(t, l, "lab")
	unblock := blockLedger(t, l)

	retries := 0
	l.sleep = func(d time.Duration) {
		clock.up += d
		if retries++; retries == 3 {
			unblock()
		}
	}
	held, expires, err := l.Renew(id, clock.up+leaseTTL)
	if err != nil || !held {
		t.Fatalf("renewal after the database came free: held=%v err=%v", held, err)
	}
	// Expiries are kept in whole milliseconds.
	if want := (clock.up + leaseTTL).Truncate(time.Millisecond); expires != want {
		t.Fatalf("expiry = %v, want a full term from the successful attempt (%v)", expires, want)
	}
}

func TestRegularIntervalsVaryWithinTheirJitter(t *testing.T) {
	l := testLedger(t, newFakeClock())
	low, high := leaseRenewAfter, leaseRenewAfter
	for range 1000 {
		d := l.jittered(leaseRenewAfter)
		low, high = min(low, d), max(high, d)
	}
	spread := time.Duration(scheduleJitter * float64(leaseRenewAfter))
	if low < leaseRenewAfter-spread || high > leaseRenewAfter+spread {
		t.Fatalf("intervals ranged %v to %v, outside %v ± %v", low, high, leaseRenewAfter, spread)
	}
	if high-low < spread {
		t.Fatalf("intervals ranged only %v to %v: no jitter to speak of", low, high)
	}
}

// model is the ledger's rules written the plainest way: a list of rows
// and loops over it. The ledger and the model are given the same sequence
// of events and must agree after every one.
type model struct {
	clock *fakeClock
	rows  []*modelLease
}

type modelLease struct {
	id       int64
	pool     string
	priority int64
	holding  bool
	ended    bool
	boot     string
	queued   int64 // uptime, milliseconds
	expires  int64
}

func (m *model) now() int64 { return m.clock.up.Milliseconds() }

func (m *model) counts(r *modelLease) bool {
	return !r.ended && r.boot == m.clock.boot && r.expires > m.now()
}

func (m *model) enqueue(pool string, priority int) int64 {
	r := &modelLease{
		id:       int64(len(m.rows) + 1),
		pool:     pool,
		priority: int64(priority),
		boot:     m.clock.boot,
		queued:   m.now(),
		expires:  m.now() + leaseTTL.Milliseconds(),
	}
	m.rows = append(m.rows, r)
	return r.id
}

func (m *model) holders(pool string) []int64 {
	var ids []int64
	for _, r := range m.rows {
		if r.pool == pool && r.holding && m.counts(r) {
			ids = append(ids, r.id)
		}
	}
	return ids
}

func (m *model) queue(pool string) []int64 {
	var waiting []*modelLease
	for _, r := range m.rows {
		if r.pool == pool && !r.holding && m.counts(r) {
			waiting = append(waiting, r)
		}
	}
	rank := func(r *modelLease) int64 {
		return r.priority + (m.now()-r.queued)/agingInterval.Milliseconds()
	}
	sort.SliceStable(waiting, func(i, j int) bool { return rank(waiting[i]) > rank(waiting[j]) })
	var ids []int64
	for _, r := range waiting {
		ids = append(ids, r.id)
	}
	return ids
}

func (m *model) tryAdmit(id int64, size int) Standing {
	r := m.rows[id-1]
	if !m.counts(r) {
		return StandingLapsed
	}
	if r.holding {
		return StandingHolding
	}
	free := size - len(m.holders(r.pool))
	for place, waiter := range m.queue(r.pool) {
		if place < free && waiter == id {
			r.holding = true
			r.expires = m.now() + leaseTTL.Milliseconds()
			return StandingHolding
		}
	}
	if r.expires-m.now() <= (leaseTTL - leaseRenewAfter).Milliseconds() {
		r.expires = m.now() + leaseTTL.Milliseconds()
	}
	return StandingWaiting
}

func (m *model) renew(id int64) bool {
	r := m.rows[id-1]
	if !m.counts(r) {
		return false
	}
	r.expires = m.now() + leaseTTL.Milliseconds()
	return true
}

func (m *model) end(id int64) { m.rows[id-1].ended = true }

// endedRows returns every ended lease as text, by id.
func endedRows(t *testing.T, l *Ledger) map[int64]string {
	t.Helper()
	rows, err := l.db.Query(`
		SELECT id, pool, priority, state, owner, pid, boot_id, queued_up_ms, expires_up_ms,
		       queued_at, COALESCE(admitted_at, ''), ended_at, end_reason
		FROM lease WHERE ended_at IS NOT NULL`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	ended := map[int64]string{}
	for rows.Next() {
		var id int64
		fields := make([]any, 13)
		for i := range fields {
			fields[i] = new(sql.RawBytes)
		}
		fields[0] = &id
		if err := rows.Scan(fields...); err != nil {
			t.Fatal(err)
		}
		var text []string
		for _, f := range fields[1:] {
			text = append(text, string(*f.(*sql.RawBytes)))
		}
		ended[id] = strings.Join(text, "|")
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return ended
}

const (
	modelSeeds = 40
	modelSteps = 300
)

func TestTheLedgerAgreesWithANaiveModel(t *testing.T) {
	pools := map[string]int{"solo": 1, "duo": 2}
	poolNames := []string{"duo", "solo"}

	for seed := uint64(1); seed <= modelSeeds; seed++ {
		t.Run(fmt.Sprint("seed ", seed), func(t *testing.T) {
			draw := rand.New(rand.NewPCG(seed, 0))
			clock := newFakeClock()
			l := testLedger(t, clock)
			m := &model{clock: clock}

			lapsed := map[int64]bool{}      // leases seen not counting; they must never count again
			everEnded := map[int64]string{} // ended rows as first seen; they must never change
			var leases []int64              // every lease, ended or not
			var history []string            // the events so far, for a failure report
			fail := func(format string, args ...any) {
				t.Helper()
				t.Fatalf("%s\nafter:\n  %s", fmt.Sprintf(format, args...), strings.Join(history, "\n  "))
			}

			for step := range modelSteps {
				switch op := draw.IntN(100); {
				case op < 20 || len(leases) == 0:
					pool, priority := poolNames[draw.IntN(len(poolNames))], draw.IntN(3)
					history = append(history, fmt.Sprintf("enqueue %s priority %d", pool, priority))
					got, want := enqueue(t, l, pool, priority), m.enqueue(pool, priority)
					if got != want {
						fail("new lease has id %d, model says %d", got, want)
					}
					leases = append(leases, got)
				case op < 55:
					id := leases[draw.IntN(len(leases))]
					size := pools[m.rows[id-1].pool]
					history = append(history, fmt.Sprintf("visit %d", id))
					if got, want := visit(t, l, id, size), m.tryAdmit(id, size); got != want {
						fail("visit by lease %d: standing %d, model says %d", id, got, want)
					}
				case op < 70:
					id := leases[draw.IntN(len(leases))]
					history = append(history, fmt.Sprintf("renew %d", id))
					if got, want := renew(t, l, clock, id), m.renew(id); got != want {
						fail("renewal of lease %d: held=%v, model says %v", id, got, want)
					}
				case op < 78:
					id := leases[draw.IntN(len(leases))]
					history = append(history, fmt.Sprintf("end %d", id))
					if err := l.End(id); err != nil {
						t.Fatal(err)
					}
					m.end(id)
				case op < 96:
					// Mostly short steps, sometimes most of a term.
					d := time.Duration(draw.IntN(4000)) * time.Millisecond
					if draw.IntN(4) == 0 {
						d = time.Duration(draw.IntN(int(leaseTTL.Milliseconds()))) * time.Millisecond
					}
					history = append(history, fmt.Sprintf("%v passes", d))
					clock.up += d
					clock.wall = clock.wall.Add(d)
				case op < 99:
					history = append(history, "the machine sleeps for hours")
					clock.wall = clock.wall.Add(time.Duration(1+draw.IntN(12)) * time.Hour)
				default:
					history = append(history, "the machine reboots")
					clock.boot = fmt.Sprintf("boot-after-step-%d", step)
					clock.up = time.Duration(draw.IntN(120)) * time.Second
				}

				counting := map[int64]bool{}
				for _, pool := range poolNames {
					gotHolders, err := l.Holders(pool)
					if err != nil {
						t.Fatal(err)
					}
					gotQueue, err := l.Queue(pool)
					if err != nil {
						t.Fatal(err)
					}
					if want := m.holders(pool); !slices.Equal(gotHolders, want) {
						fail("pool %s is held by %v, model says %v", pool, gotHolders, want)
					}
					if want := m.queue(pool); !slices.Equal(gotQueue, want) {
						fail("pool %s queue is %v, model says %v", pool, gotQueue, want)
					}
					// The properties themselves, checked without the model.
					if len(gotHolders) > pools[pool] {
						fail("pool %s of size %d has %d holders: %v", pool, pools[pool], len(gotHolders), gotHolders)
					}
					for _, id := range append(gotHolders, gotQueue...) {
						counting[id] = true
					}
				}
				for _, id := range leases {
					if counting[id] && lapsed[id] {
						fail("lease %d counts again after it had stopped counting", id)
					}
					if !counting[id] {
						lapsed[id] = true
					}
				}

				var total int
				if err := l.db.QueryRow("SELECT COUNT(id) FROM lease").Scan(&total); err != nil {
					t.Fatal(err)
				}
				if total != len(leases) {
					fail("the ledger has %d rows after %d leases were taken", total, len(leases))
				}
				for id, row := range endedRows(t, l) {
					if first, seen := everEnded[id]; seen && first != row {
						fail("ended lease %d changed:\n  was %s\n  now %s", id, first, row)
					}
					everEnded[id] = row
				}
			}
		})
	}
}

func TestExclusiveAdmissionKillsStalledLapsedHolderOnce(t *testing.T) {
	clock := newFakeClock()
	l := testLedger(t, clock)
	polls := 0
	l.sleep = func(d time.Duration) {
		clock.up += d
		polls++
		if polls > 10 {
			t.Fatal("Acquire did not admit waiter after predecessor lapsed")
		}
	}

	type killCall struct {
		pgid  int
		token string
	}
	var killed []killCall
	l.killStalled = func(pgid int, token string) error {
		killed = append(killed, killCall{pgid: pgid, token: token})
		return nil
	}

	// Holder 1 takes exclusive pool "lab", records its pgid+token, then stalls.
	h1, err := l.Acquire(&AcquireArgs{
		LeaseRequest: LeaseRequest{Pool: "lab", Owner: "first", Token: "tok-1"},
		Size:         1,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Stop h1's background renewer without ending the row so it simulates a
	// frozen/crashed holder whose lease lapses.
	close(h1.stop)
	<-h1.kept
	if err := l.SetProcess(h1.ID(), 4242, 4242, "tok-1"); err != nil {
		t.Fatal(err)
	}

	// Shared pool (size 2) also has a lapsed holder: must NOT be killed.
	s1, err := l.Acquire(&AcquireArgs{
		LeaseRequest: LeaseRequest{Pool: "duo", Owner: "shared", Token: "tok-shared"},
		Size:         2,
	})
	if err != nil {
		t.Fatal(err)
	}
	close(s1.stop)
	<-s1.kept
	if err := l.SetProcess(s1.ID(), 5151, 5151, "tok-shared"); err != nil {
		t.Fatal(err)
	}

	clock.up += leaseTTL + time.Second

	// New holder takes "lab" (size 1): must kill stalled holder (4242, tok-1) once.
	h2, err := l.Acquire(&AcquireArgs{
		LeaseRequest: LeaseRequest{Pool: "lab", Owner: "second", Token: "tok-2"},
		Size:         1,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer h2.Release()

	// New holder takes "duo" (size 2): must not kill shared pool's lapsed holder.
	s2, err := l.Acquire(&AcquireArgs{
		LeaseRequest: LeaseRequest{Pool: "duo", Owner: "shared-2", Token: "tok-shared-2"},
		Size:         2,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Release()

	if len(killed) != 1 || killed[0] != (killCall{pgid: 4242, token: "tok-1"}) {
		t.Fatalf("killStalled calls = %+v, want [{pgid:4242 token:tok-1}]", killed)
	}

	// Verify h1 was marked lapsed so a later holder never kills it a second time.
	var reason string
	if err := l.db.QueryRow(`SELECT COALESCE(end_reason, '') FROM lease WHERE id = ?`, h1.ID()).Scan(&reason); err != nil {
		t.Fatal(err)
	}
	if reason != endLapsed {
		t.Fatalf("lapsed holder end_reason = %q, want %q", reason, endLapsed)
	}

	// A holder from a previous boot must NEVER be killed after reboot (PIDs reset).
	clock.boot = "boot-2"
	clock.up = time.Second
	h3, err := l.Acquire(&AcquireArgs{
		LeaseRequest: LeaseRequest{Pool: "lab", Owner: "after-reboot", Token: "tok-3"},
		Size:         1,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer h3.Release()
	if len(killed) != 1 {
		t.Fatalf("killStalled was called across a reboot: %+v", killed)
	}
}

func TestSchemaV1MigratesToV2(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.db")
	db, err := sql.Open(ledgerDriver, path)
	if err != nil {
		t.Fatal(err)
	}
	v1Schema := `
CREATE TABLE lease (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    pool          TEXT    NOT NULL CHECK (pool <> ''),
    priority      INTEGER NOT NULL,
    state         TEXT    NOT NULL CHECK (state IN ('waiting', 'holding')),
    owner         TEXT    NOT NULL,
    pid           INTEGER NOT NULL,
    boot_id       TEXT    NOT NULL CHECK (boot_id <> ''),
    queued_up_ms  INTEGER NOT NULL,
    expires_up_ms INTEGER NOT NULL,
    queued_at     TEXT    NOT NULL,
    admitted_at   TEXT,
    ended_at      TEXT,
    end_reason    TEXT    CHECK (end_reason IN ('released', 'revoked', 'lapsed')),
    CHECK ((ended_at IS NULL) = (end_reason IS NULL)),
    CHECK ((state = 'holding') = (admitted_at IS NOT NULL))
) STRICT;
PRAGMA user_version = 1;
INSERT INTO lease (pool, priority, state, owner, pid, boot_id, queued_up_ms, expires_up_ms, queued_at, admitted_at, ended_at, end_reason)
VALUES ('lab', 0, 'holding', 'old', 100, 'boot-0', 1000, 31000, '2026-11-30T00:00:00Z', '2026-11-30T00:00:00Z', '2026-11-30T00:00:10Z', 'released');
`
	if _, err := db.Exec(v1Schema); err != nil {
		t.Fatal(err)
	}
	db.Close()

	clock := newFakeClock()
	l, err := openLedger(path, clock)
	if err != nil {
		t.Fatalf("openLedger on v1 db: %v", err)
	}
	defer l.Close()

	var version int
	if err := l.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != ledgerSchemaVersion {
		t.Fatalf("user_version = %d, want %d", version, ledgerSchemaVersion)
	}
	id, err := l.ClaimImmediate(&LeaseRequest{Pool: "job:1", Owner: "test", Token: "tok-mig"})
	if err != nil {
		t.Fatalf("ClaimImmediate after migration: %v", err)
	}
	if err := l.RegisterJobNotice("1", id, &NotifySpec{Kind: NotifyWebhook, Target: "http://example.invalid/hook"}); err != nil {
		t.Fatalf("RegisterJobNotice after migration: %v", err)
	}
	if owner, err := l.ClaimSubmission("key-mig", "1"); err != nil || owner != "1" {
		t.Fatalf("ClaimSubmission after migration: owner %q, err %v", owner, err)
	}
	if err := l.RegisterJobNotice("2", id, &NotifySpec{Kind: NotifyT3, Target: "thread-1", Held: true}); err != nil {
		t.Fatalf("RegisterJobNotice held, after migration: %v", err)
	}
	if _, err := l.collectNotice("2", JobDone, 1, id, "thread-1"); err != nil {
		t.Fatalf("collectNotice after migration: %v", err)
	}
	var tables int
	if err := l.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name = 'job_waiter'`).Scan(&tables); err != nil || tables != 0 {
		t.Fatalf("job_waiter survived the migration: %d, %v", tables, err)
	}
}

func TestPoolSnapshotsShowHoldersWaitersAndAgingOrder(t *testing.T) {
	clock := newFakeClock()
	l := testLedger(t, clock)

	hID, err := l.Enqueue(&LeaseRequest{Pool: "lab", Priority: 0, Owner: "device-test", JobID: "1"})
	if err != nil {
		t.Fatal(err)
	}
	if got := visit(t, l, hID, 1); got != StandingHolding {
		t.Fatalf("holder standing = %d, want holding", got)
	}
	// Internal job lease must be excluded from user PoolSnapshots.
	if _, err := l.ClaimImmediate(&LeaseRequest{Pool: "job:1", Owner: "job 1", JobID: "1"}); err != nil {
		t.Fatal(err)
	}

	lowID, err := l.Enqueue(&LeaseRequest{Pool: "lab", Priority: 0, Owner: "low-job", JobID: "2"})
	if err != nil {
		t.Fatal(err)
	}
	// Age lowID by 2 minutes (effective priority becomes 2).
	for waited := time.Duration(0); waited < 2*agingInterval; waited += leaseRenewAfter {
		clock.up += leaseRenewAfter
		renew(t, l, clock, hID)
		visit(t, l, lowID, 1)
	}
	midID, err := l.Enqueue(&LeaseRequest{Pool: "lab", Priority: 1, Owner: "mid-job", JobID: "3"})
	if err != nil {
		t.Fatal(err)
	}

	snaps, err := l.PoolSnapshots(map[string]int{"lab": 1, "unity": 2})
	if err != nil {
		t.Fatal(err)
	}
	if len(snaps) != 2 || snaps[0].Name != "lab" || snaps[1].Name != "unity" {
		t.Fatalf("unexpected pools: %+v", snaps)
	}
	lab := snaps[0]
	if len(lab.Holders) != 1 || lab.Holders[0].ID != hID || lab.Holders[0].JobID != "1" {
		t.Fatalf("lab holders = %+v", lab.Holders)
	}
	if len(lab.Waiters) != 2 {
		t.Fatalf("lab waiters = %+v, want 2", lab.Waiters)
	}
	// Aged lowID (priority 0 + 2 aging = 2) must precede midID (priority 1).
	if lab.Waiters[0].ID != lowID || lab.Waiters[0].EffectivePriority != 2 || lab.Waiters[0].QueuePos != 1 {
		t.Errorf("waiter[0] = %+v, want id=%d eff=2 pos=1", lab.Waiters[0], lowID)
	}
	if lab.Waiters[1].ID != midID || lab.Waiters[1].EffectivePriority != 1 || lab.Waiters[1].QueuePos != 2 {
		t.Errorf("waiter[1] = %+v, want id=%d eff=1 pos=2", lab.Waiters[1], midID)
	}

	byJob, err := l.JobLeases()
	if err != nil {
		t.Fatal(err)
	}
	if len(byJob["1"]) != 1 || len(byJob["2"]) != 1 || len(byJob["3"]) != 1 {
		t.Fatalf("JobLeases = %+v", byJob)
	}
}

func TestASubmissionBelongsToTheFirstJobThatClaimsIt(t *testing.T) {
	l := testLedger(t, newFakeClock())
	if owner, err := l.SubmissionOwner("key"); err != nil || owner != "" {
		t.Fatalf("unclaimed key: owner %q, err %v; want none", owner, err)
	}
	if owner, err := l.ClaimSubmission("key", "7"); err != nil || owner != "7" {
		t.Fatalf("first claim: owner %q, err %v; want 7", owner, err)
	}
	if owner, err := l.ClaimSubmission("key", "8"); err != nil || owner != "7" {
		t.Fatalf("second claim: owner %q, err %v; want the first job, 7", owner, err)
	}
	if owner, err := l.SubmissionOwner("key"); err != nil || owner != "7" {
		t.Fatalf("after both claims: owner %q, err %v; want 7", owner, err)
	}
	for _, forbidden := range []string{
		`UPDATE job_submission SET job_id = '8' WHERE submission = 'key'`,
		`DELETE FROM job_submission WHERE submission = 'key'`,
	} {
		if _, err := l.db.Exec(forbidden); err == nil {
			t.Errorf("%s succeeded; the schema should refuse it", forbidden)
		}
	}
}
