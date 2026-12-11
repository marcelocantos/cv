// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The ledger's timing as a user of the binary sees it (ledger.go):
// a lease runs for leaseTerm and its owner renews it leaseRenewal after
// each success. leaseTermSlack allows for polling and process start-up.
const (
	leaseTerm      = 30 * time.Second
	leaseRenewal   = 10 * time.Second
	leaseTermSlack = 3 * time.Second
)

// machine stands in for one user's machine: the state and config that
// every cv process on it shares, and a directory the recipes of different
// projects can all see.
type machine struct {
	t    *testing.T
	root string
}

func newMachine(t *testing.T) *machine {
	t.Helper()
	m := &machine{t: t, root: t.TempDir()}
	for _, d := range []string{"state", "config", "shared"} {
		if err := os.Mkdir(filepath.Join(m.root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	m.admission(roomyAdmission)
	return m
}

// admission writes the machine's admission settings.
func (m *machine) admission(content string) {
	m.t.Helper()
	if err := os.WriteFile(filepath.Join(m.root, "config", "admission.yaml"), []byte(content), 0o644); err != nil {
		m.t.Fatal(err)
	}
}

func (m *machine) shared(name string) string { return filepath.Join(m.root, "shared", name) }

func (m *machine) exists(name string) bool {
	_, err := os.Stat(m.shared(name))
	return err == nil
}

// project makes a project on this machine. SHARED in the cvfile is
// replaced by the directory all the machine's projects can see.
func (m *machine) project(cvfile string) string {
	return project(m.t, strings.ReplaceAll(cvfile, "SHARED", filepath.Join(m.root, "shared")))
}

func (m *machine) pools(content string) {
	m.t.Helper()
	if err := os.WriteFile(filepath.Join(m.root, "config", "pools.yaml"), []byte(content), 0o644); err != nil {
		m.t.Fatal(err)
	}
}

func (m *machine) cv(dir string, args ...string) *exec.Cmd {
	cmd := exec.Command(cvBin, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"CV_STATE_HOME="+filepath.Join(m.root, "state"),
		"CV_CONFIG_HOME="+filepath.Join(m.root, "config"))
	return cmd
}

// detach starts target in dir as a detached job and returns its id.
func (m *machine) detach(dir, target string) string {
	m.t.Helper()
	out, err := m.cv(dir, "-d", target).Output()
	if err != nil {
		m.t.Fatalf("cv -d %s: %v", target, err)
	}
	id := strings.TrimSpace(string(out))
	m.t.Cleanup(func() { m.cv(dir, "-cancel", id).Run() })
	return id
}

// wait blocks until the job ends and returns its exit code and its log.
func (m *machine) wait(dir, id string) (int, string) {
	m.t.Helper()
	cmd := m.cv(dir, "-wait", id)
	if err := cmd.Run(); err != nil && cmd.ProcessState == nil {
		m.t.Fatalf("cv -wait: %v", err)
	}
	log, err := m.cv(dir, "-log", id).Output()
	if err != nil {
		m.t.Fatalf("cv -log: %v", err)
	}
	return cmd.ProcessState.ExitCode(), string(log)
}

// A recipe that notices company: it fails to make the busy directory if
// another copy of itself is between its mkdir and its rmdir.
const exclusiveRecipe = `
    mkdir SHARED/busy || touch SHARED/overlap
    sleep 1
    rmdir SHARED/busy || true
`

func TestPoolNodesInSeparateJobsNeverOverlap(t *testing.T) {
	m := newMachine(t)
	a := m.project("!use [pool: lab]:" + exclusiveRecipe)
	b := m.project("!use [pool: lab]:" + exclusiveRecipe)

	idA := m.detach(a, "use")
	idB := m.detach(b, "use")
	codeA, logA := m.wait(a, idA)
	codeB, logB := m.wait(b, idB)

	if codeA != 0 || codeB != 0 {
		t.Fatalf("jobs exited %d and %d, want 0 and 0\n%s\n%s", codeA, codeB, logA, logB)
	}
	if m.exists("overlap") {
		t.Fatal("two nodes in a pool of size 1 ran at the same time")
	}
	// Both jobs start within the first one's one-second recipe, so one of
	// them must have had to wait. Without this the test would also pass
	// if the jobs happened to run one after the other.
	if !strings.Contains(logA+logB, `waiting for pool "lab"`) {
		t.Fatalf("neither job waited for the pool:\n%s\n%s", logA, logB)
	}
}

func TestPoolNodesInOneRunNeverOverlap(t *testing.T) {
	m := newMachine(t)
	dir := m.project("!all: one two\n\n!one [pool: lab]:" + exclusiveRecipe + "\n!two [pool: lab]:" + exclusiveRecipe)

	if out, err := m.cv(dir, "-j", "8", "all").CombinedOutput(); err != nil {
		t.Fatalf("cv all: %v\n%s", err, out)
	}
	if m.exists("overlap") {
		t.Fatal("two nodes of one run, in a pool of size 1, ran at the same time")
	}
}

func TestPoolSizeComesFromTheMachineFile(t *testing.T) {
	m := newMachine(t)
	m.pools("# two seats\nduo: 2\n")
	// Each recipe ends only once the other has started, so both finish
	// only if the pool lets two run together.
	a := m.project(`
!use [pool: duo]:
    touch SHARED/a.started
    until test -e SHARED/b.started; do sleep 0.05; done
    touch SHARED/a.done
`)
	b := m.project(`
!use [pool: duo]:
    touch SHARED/b.started
    until test -e SHARED/a.started; do sleep 0.05; done
    touch SHARED/b.done
`)
	m.detach(a, "use")
	m.detach(b, "use")
	waitFor(t, "both recipes to run together", func() bool {
		return m.exists("a.done") && m.exists("b.done")
	})
}

func TestPoolSlotIsFreedWhenItsHolderIsKilled(t *testing.T) {
	if testing.Short() {
		t.Skip("waits for a lease to run out")
	}
	t.Parallel()
	m := newMachine(t)
	holder := m.project(`
!hold [pool: lab]:
    touch SHARED/holding
    sleep 60
`)
	next := m.project(`
!use [pool: lab]:
    touch SHARED/used
`)
	id := m.detach(holder, "hold")
	waitFor(t, "the holder to take the pool", func() bool { return m.exists("holding") })

	// The second node must be seen waiting before the holder dies;
	// otherwise this would pass with no pool at all.
	waitLog := m.shared("waiter.log")
	logFile, err := os.Create(waitLog)
	if err != nil {
		t.Fatal(err)
	}
	defer logFile.Close()
	waiter := m.cv(next, "use")
	waiter.Stderr = logFile
	if err := waiter.Start(); err != nil {
		t.Fatal(err)
	}
	defer waiter.Process.Kill()
	waitFor(t, "the second node to wait for the pool", func() bool {
		data, _ := os.ReadFile(waitLog)
		return strings.Contains(string(data), `waiting for pool "lab"`)
	})
	if m.exists("used") {
		t.Fatal("the second node ran while the first still held the pool")
	}

	// Kill the holder the way a crash would: no chance to release.
	data, err := os.ReadFile(filepath.Join(m.root, "state", "jobs", id, "pid"))
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatal(err)
	}
	syscall.Kill(-pid, syscall.SIGKILL)
	killed := time.Now()

	// Nothing tells the ledger that the holder died. Its lease stops
	// counting when the term it last renewed runs out, so the slot frees
	// within one term and not before the renewal it had already made.
	// The bound allows a heavily loaded machine 15 s of scheduling delay;
	// a lease that ran for two terms (the drill's planted fault) still
	// fails it.
	waitForWithin(t, leaseTerm+15*time.Second, "the waiting node to get the freed slot", func() bool { return m.exists("used") })
	if freed := time.Since(killed); freed < leaseTerm-leaseRenewal-leaseTermSlack {
		t.Fatalf("the slot was freed %v after the kill, sooner than a lease could have run out", freed)
	}
}

func TestInvalidPoolNameIsRejected(t *testing.T) {
	m := newMachine(t)
	dir := m.project("!use [pool: ../elsewhere]:\n    true\n")
	out, err := m.cv(dir, "use").CombinedOutput()
	if err == nil || !strings.Contains(string(out), "invalid pool name") {
		t.Fatalf("want an invalid pool name error, got %v\n%s", err, out)
	}
}

func TestMalformedPoolsFileIsAnError(t *testing.T) {
	m := newMachine(t)
	m.pools("lab: many\n")
	dir := m.project("!use [pool: lab]:\n    touch SHARED/ran\n")
	out, err := m.cv(dir, "use").CombinedOutput()
	if err == nil || !strings.Contains(string(out), "pools.yaml:1") {
		t.Fatalf("want an error naming pools.yaml:1, got %v\n%s", err, out)
	}
	if m.exists("ran") {
		t.Fatal("the recipe ran although its pool's size could not be read")
	}
}
