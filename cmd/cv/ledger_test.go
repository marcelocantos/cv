// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// These tests run the built binary as separate processes sharing one
// machine's ledger, and judge it by what the recipes themselves wrote,
// never by what the ledger says about itself.

// startQueued starts a cv process whose recipe has to wait for a pool,
// and returns once that process has said it is waiting: it is then in
// the queue, behind everything queued before this call returned.
func (m *machine) startQueued(dir string, args ...string) *exec.Cmd {
	m.t.Helper()
	log, err := os.CreateTemp(m.root, "waiter-*.log")
	if err != nil {
		m.t.Fatal(err)
	}
	m.t.Cleanup(func() { log.Close() })
	cmd := m.cv(dir, args...)
	cmd.Stderr = log
	if err := cmd.Start(); err != nil {
		m.t.Fatal(err)
	}
	m.t.Cleanup(func() { cmd.Process.Kill() })
	waitFor(m.t, fmt.Sprintf("cv %s to queue for its pool", strings.Join(args, " ")), func() bool {
		data, _ := os.ReadFile(log.Name())
		return strings.Contains(string(data), "is waiting for pool")
	})
	return cmd
}

func (m *machine) lines(name string) []string {
	m.t.Helper()
	data, err := os.ReadFile(m.shared(name))
	if err != nil {
		m.t.Fatal(err)
	}
	return strings.Fields(string(data))
}

func (m *machine) touch(name string) {
	m.t.Helper()
	if err := os.WriteFile(m.shared(name), nil, 0o644); err != nil {
		m.t.Fatal(err)
	}
}

// A recipe that holds its pool until the test says go.
const holdUntilGo = `
!hold [pool: lab]:
    touch SHARED/holding
    while [ ! -e SHARED/go ]; do sleep 0.05; done
`

// queueBehindAHolder fills pool "lab" and returns the holder's process.
func (m *machine) queueBehindAHolder() *exec.Cmd {
	m.t.Helper()
	holder := m.cv(m.project(holdUntilGo), "hold")
	// Stop the holder in a process group of its own. Stopped in the test's
	// group, it shares that group with whatever ran the tests, and on a
	// macOS CI runner that wedged the runner itself: the job never ended,
	// not even at its step timeout.
	holder.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := holder.Start(); err != nil {
		m.t.Fatal(err)
	}
	m.t.Cleanup(func() { holder.Process.Kill() })
	waitFor(m.t, "the holder to take the pool", func() bool { return m.exists("holding") })
	return holder
}

func (m *machine) signs(name string) string {
	return m.project("!use [pool: lab]:\n    echo " + name + " >> SHARED/order\n")
}

func TestAPoolUnderLoadNeverExceedsItsSize(t *testing.T) {
	const (
		size      = 3
		processes = 12
	)
	m := newMachine(t)
	m.pools(fmt.Sprintf("crowd: %d\n", size))

	var running []*exec.Cmd
	for range processes {
		dir := m.project(`
!use [pool: crowd]:
    echo start >> SHARED/events
    sleep 0.4
    echo end >> SHARED/events
`)
		cmd := m.cv(dir, "use")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		running = append(running, cmd)
	}
	for _, cmd := range running {
		if err := cmd.Wait(); err != nil {
			t.Fatalf("cv use: %v", err)
		}
	}

	// A recipe writes "start" after it has the slot and "end" before it
	// gives it back, so the recipes between a start and its end in this
	// file were all holding the pool together.
	inside, most, starts := 0, 0, 0
	for _, event := range m.lines("events") {
		switch event {
		case "start":
			starts++
			inside++
		case "end":
			inside--
		}
		most = max(most, inside)
	}
	if starts != processes || inside != 0 {
		t.Fatalf("%d recipes started and %d never ended, want %d and 0", starts, inside, processes)
	}
	if most > size {
		t.Fatalf("%d recipes held a pool of size %d at once", most, size)
	}
	// Without this the test would pass if the recipes ran one at a time.
	if most < size {
		t.Fatalf("at most %d recipes ran at once; the pool admits %d", most, size)
	}
}

func TestAHigherPriorityWaiterGoesFirst(t *testing.T) {
	m := newMachine(t)
	holder := m.queueBehindAHolder()
	low := m.startQueued(m.signs("low"), "use")
	high := m.startQueued(m.signs("high"), "-priority", "5", "use")

	m.touch("go")
	for _, cmd := range []*exec.Cmd{holder, low, high} {
		if err := cmd.Wait(); err != nil {
			t.Fatalf("cv: %v", err)
		}
	}
	if got := strings.Join(m.lines("order"), " "); got != "high low" {
		t.Fatalf("the waiters ran in the order %q, want the later, higher-priority one first", got)
	}
}

func TestWaitersOfEqualPriorityGoInArrivalOrder(t *testing.T) {
	m := newMachine(t)
	holder := m.queueBehindAHolder()
	waiters := []*exec.Cmd{holder}
	var want []string
	for _, name := range []string{"first", "second", "third", "fourth"} {
		waiters = append(waiters, m.startQueued(m.signs(name), "use"))
		want = append(want, name)
	}

	m.touch("go")
	for _, cmd := range waiters {
		if err := cmd.Wait(); err != nil {
			t.Fatalf("cv: %v", err)
		}
	}
	if got := strings.Join(m.lines("order"), " "); got != strings.Join(want, " ") {
		t.Fatalf("the waiters ran in the order %q, want arrival order", got)
	}
}

func TestALongRecipeKeepsItsSlotPastOneLeaseTerm(t *testing.T) {
	if testing.Short() {
		t.Skip("holds a pool for longer than a lease term")
	}
	t.Parallel()
	m := newMachine(t)
	held := leaseTerm + leaseRenewal
	holder := m.cv(m.project(fmt.Sprintf(`
!hold [pool: lab]:
    touch SHARED/holding
    sleep %d
    touch SHARED/finished
`, int(held.Seconds()))), "hold")
	if err := holder.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { holder.Process.Kill() })
	waitFor(t, "the holder to take the pool", func() bool { return m.exists("holding") })

	// The waiter's recipe records whether the holder was still at work
	// when it was let in.
	waiter := m.startQueued(m.project(`
!use [pool: lab]:
    [ -e SHARED/finished ] || touch SHARED/overlap
`), "use")

	if err := holder.Wait(); err != nil {
		t.Fatalf("cv hold: %v", err)
	}
	if err := waiter.Wait(); err != nil {
		t.Fatalf("cv use: %v", err)
	}
	if m.exists("overlap") {
		t.Fatalf("a waiter was let into the pool while a recipe of %v still held it", held)
	}
}

// 🎯T22: a holder stalled past its expiry (a heavily loaded machine)
// keeps its slot when nobody took it meanwhile, and its recipe runs on.
func TestAStalledHolderWhoseSlotIsUntakenCarriesOn(t *testing.T) {
	if testing.Short() {
		t.Skip("waits for a lease to run out")
	}
	t.Parallel()
	m := newMachine(t)
	holder := m.cv(m.project(`
!hold [pool: lab]:
    touch SHARED/holding
    while [ ! -e SHARED/go ]; do sleep 0.2; done
    touch SHARED/finished
`), "hold")
	if err := holder.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(holder.Process.Pid, syscall.SIGCONT)
		_ = holder.Process.Kill()
	})
	waitFor(t, "the holder to take the pool", func() bool { return m.exists("holding") })

	// Stall the cv process (not its recipe) past its lease's expiry.
	if err := syscall.Kill(holder.Process.Pid, syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	time.Sleep(leaseTerm + leaseTermSlack)
	if err := syscall.Kill(holder.Process.Pid, syscall.SIGCONT); err != nil {
		t.Fatal(err)
	}
	// Its overdue renewal runs at once; give it time to find the lapse.
	time.Sleep(leaseTermSlack)
	if err := os.WriteFile(m.shared("go"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := holder.Wait(); err != nil {
		t.Fatalf("a holder whose slot nobody took failed after a stall: %v", err)
	}
	if !m.exists("finished") {
		t.Fatal("the stalled holder's recipe did not finish")
	}
}

func TestStalledExclusivePoolHolderIsKilledBeforeNextStarts(t *testing.T) {
	if testing.Short() {
		t.Skip("waits for a lease to run out")
	}
	t.Parallel()
	m := newMachine(t)
	holderDir := m.project(`
!hold [pool: lab]:
    sleep 60 &
    echo $! > SHARED/child.pid
    touch SHARED/holding
    wait
`)
	holder := m.cv(holderDir, "hold")
	if err := holder.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(holder.Process.Pid, syscall.SIGCONT)
		_ = holder.Process.Kill()
		_ = holder.Wait()
	})
	waitFor(t, "the holder to take the pool", func() bool { return m.exists("holding") })
	data, err := os.ReadFile(m.shared("child.pid"))
	if err != nil {
		t.Fatal(err)
	}
	childPID, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Kill(childPID, syscall.SIGKILL) })

	// Freeze the holder cv process (not its recipe!) so it cannot renew its
	// lease, while its recipe remains alive in its own process group.
	if err := syscall.Kill(holder.Process.Pid, syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}

	waiterDir := m.project(fmt.Sprintf(`
!use [pool: lab]:
    kill -0 %d 2>/dev/null && touch SHARED/stalled-still-alive || true
    touch SHARED/waiter-ran
`, childPID))
	waiter := m.startQueued(waiterDir, "use")

	waitForWithin(t, leaseTerm+leaseTermSlack+5*leaseRenewal/10, "the waiter to kill the stalled holder and run", func() bool {
		return m.exists("waiter-ran")
	})
	if err := waiter.Wait(); err != nil {
		t.Fatalf("waiter cv failed: %v", err)
	}
	if m.exists("stalled-still-alive") {
		t.Fatalf("stalled recipe child %d was still alive when the next exclusive holder started", childPID)
	}
	if processAlive(childPID) {
		t.Fatalf("stalled recipe child %d is still alive after waiter finished", childPID)
	}

	// Unfreeze the stalled holder: it must fail because it lost its lease.
	_ = syscall.Kill(holder.Process.Pid, syscall.SIGCONT)
	if err := holder.Wait(); err == nil {
		t.Fatalf("stalled holder exited 0 after losing its lease, want non-zero")
	}
}
