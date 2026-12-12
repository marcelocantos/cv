// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 🎯T37: a detached ad-hoc command that names no pool takes `default`.

const implicitOn = "implicit_pool: default\n"

func (m *machine) admission(content string) {
	m.t.Helper()
	path := filepath.Join(m.root, "config", "admission.yaml")
	if content == "" {
		os.Remove(path)
		return
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		m.t.Fatal(err)
	}
}

// adhoc starts `cv -d [flags] -- argv...` outside every job and returns the
// job id. A test that wants the submitter to look like it runs in a job
// passes env.
func (m *machine) adhoc(env []string, flags []string, argv ...string) string {
	m.t.Helper()
	args := append(append([]string{"-d"}, flags...), "--")
	cmd := m.cv(m.t.TempDir(), append(args, argv...)...)
	cmd.Env = append(cmd.Env, env...)
	out, err := cmd.Output()
	if err != nil {
		m.t.Fatalf("cv %v: %v", args, err)
	}
	id := strings.TrimSpace(string(out))
	m.t.Cleanup(func() { m.cv(m.t.TempDir(), "-cancel", id).Run() })
	return id
}

func (m *machine) jobLog(id string) string {
	out, _ := m.cv(m.t.TempDir(), "-log", id).Output()
	return string(out)
}

func (m *machine) waitingForDefault(id string) bool {
	return strings.Contains(m.jobLog(id), `waiting for pool "default"`)
}

// holder is a detached command that holds its slot until `release` exists.
func (m *machine) holder(env []string, flags []string, name string) string {
	m.t.Helper()
	id := m.adhoc(env, flags, "sh", "-c",
		"touch "+m.shared(name)+"; while [ ! -e "+m.shared("release")+" ]; do sleep 0.05; done")
	waitFor(m.t, name+" to start", func() bool { return m.exists(name) })
	return id
}

// statusLine is the `cv -status` row of a job.
func (m *machine) statusLine(id string) string {
	out, _ := m.cv(m.t.TempDir(), "-status").Output()
	for _, line := range strings.Split(string(out), "\n") {
		if f := strings.Fields(line); len(f) > 0 && f[0] == id {
			return line
		}
	}
	return ""
}

func TestUnpooledDetachedCommandWaitsWhenTheDefaultPoolIsFull(t *testing.T) {
	m := newMachine(t)
	m.pools("default: 6\n")
	m.admission(implicitOn)
	for i := 0; i < 6; i++ {
		m.holder(nil, nil, fmt.Sprintf("held%d", i))
	}
	seventh := m.adhoc(nil, nil, "touch", m.shared("seventh"))
	waitFor(t, "the seventh to say why it waits", func() bool { return m.waitingForDefault(seventh) })
	time.Sleep(500 * time.Millisecond)
	if m.exists("seventh") {
		t.Fatal("the seventh command started with the pool full")
	}
	// It is waiting, not ended: the job is running and status says why.
	line := m.statusLine(seventh)
	if !strings.Contains(line, "running") || !strings.Contains(line, "wait:default(#1)") {
		t.Fatalf("status of a waiting job = %q, want running and wait:default(#1)", line)
	}
	m.touch("release")
	if code, log := m.wait(t.TempDir(), seventh); code != 0 || !m.exists("seventh") {
		t.Fatalf("seventh: exit %d, ran=%v\n%s", code, m.exists("seventh"), log)
	}
}

func TestSettingOffLeavesUnpooledCommandsUnlimited(t *testing.T) {
	m := newMachine(t)
	m.pools("default: 1\n") // no admission.yaml
	m.holder(nil, nil, "held")
	id := m.adhoc(nil, nil, "touch", m.shared("ran"))
	waitFor(t, "an unpooled command to run beside the holder", func() bool { return m.exists("ran") })
	if m.waitingForDefault(id) {
		t.Fatal("a job waited for the default pool with the setting off")
	}
}

func TestRemovingTheSettingTakesEffectForTheNextJobWithoutARestart(t *testing.T) {
	m := newMachine(t)
	m.pools("default: 1\n")
	m.admission(implicitOn)
	m.holder(nil, nil, "held")
	waiting := m.adhoc(nil, nil, "touch", m.shared("waiter"))
	waitFor(t, "waiter to queue", func() bool { return m.waitingForDefault(waiting) })

	m.admission("") // remove the line
	m.adhoc(nil, nil, "touch", m.shared("next"))
	waitFor(t, "the next job to run beside the holder", func() bool { return m.exists("next") })
	if m.exists("waiter") {
		t.Fatal("the job that was already waiting kept running past the holder")
	}
	m.touch("release")
	waitFor(t, "the waiting job to run once the pool frees", func() bool { return m.exists("waiter") })
}

func TestAWaitingCommandsOwnTimeoutDoesNotRunWhileItWaits(t *testing.T) {
	if _, err := exec.LookPath("perl"); err != nil {
		t.Skip("needs perl for a command with its own timeout")
	}
	m := newMachine(t)
	m.pools("default: 1\n")
	m.admission(implicitOn)
	m.holder(nil, nil, "held")
	// perl's alarm is the command's own 2-second timeout; the wait below is longer.
	id := m.adhoc(nil, nil, "perl", "-e", "alarm 2; exec @ARGV", "sh", "-c", "sleep 1; touch "+m.shared("finished"))
	waitFor(t, "the command to queue", func() bool { return m.waitingForDefault(id) })

	// cv -wait started now keeps waiting, and returns the job's own status.
	waiter := m.cv(t.TempDir(), "-wait", id)
	if err := waiter.Start(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(3 * time.Second) // longer than the command's own timeout
	m.touch("release")
	err := waiter.Wait()
	if err != nil || !m.exists("finished") {
		t.Fatalf("cv -wait: %v, finished=%v; the timeout ran while the command waited\n%s", err, m.exists("finished"), m.jobLog(id))
	}
}

func TestWaitReturnsAWaitingJobsOwnExitStatus(t *testing.T) {
	m := newMachine(t)
	m.pools("default: 1\n")
	m.admission(implicitOn)
	m.holder(nil, nil, "held")
	id := m.adhoc(nil, nil, "sh", "-c", "exit 7")
	waitFor(t, "the command to queue", func() bool { return m.waitingForDefault(id) })
	go func() { time.Sleep(1500 * time.Millisecond); m.touch("release") }()
	if code, _ := m.wait(t.TempDir(), id); code != 7 {
		t.Fatalf("cv -wait returned %d, want the job's own 7", code)
	}
}

func TestAJobStartedFromInsideAnotherJobIsExempt(t *testing.T) {
	m := newMachine(t)
	m.pools("default: 1\n")
	m.admission(implicitOn)
	m.holder(nil, nil, "held")
	// The submitter's environment names a job that no longer exists: the
	// parent has already exited. The child is exempt all the same.
	id := m.adhoc([]string{"CV_JOB_ID=999999"}, nil, "touch", m.shared("nested"))
	waitFor(t, "the nested job to run past a full pool", func() bool { return m.exists("nested") })
	if m.waitingForDefault(id) {
		t.Fatal("a nested job waited for the default pool")
	}
}

func TestParentsFillingThePoolDoNotDeadlockOnTheirChildren(t *testing.T) {
	m := newMachine(t)
	m.pools("default: 2\n")
	m.admission(implicitOn)
	var parents []string
	for i := 0; i < 2; i++ {
		// Each parent holds a default slot and waits for a child it submits.
		parents = append(parents, m.adhoc(nil, nil, "sh", "-c",
			fmt.Sprintf("touch %s; exec %s -d -wait -- touch %s",
				m.shared(fmt.Sprintf("parent%d", i)), cvBin, m.shared(fmt.Sprintf("child%d", i)))))
	}
	for i := 0; i < 2; i++ {
		waitFor(t, "a child to run with the pool full of parents", func() bool { return m.exists(fmt.Sprintf("child%d", i)) })
	}
	for _, id := range parents {
		if code, log := m.wait(t.TempDir(), id); code != 0 {
			t.Fatalf("parent %s exited %d:\n%s", id, code, log)
		}
	}
}

func TestAnExplicitPoolIsUnchanged(t *testing.T) {
	m := newMachine(t)
	m.pools("default: 1\nlab: 1\n")
	m.admission(implicitOn)
	m.holder(nil, nil, "held") // takes default
	m.adhoc(nil, []string{"-pool", "lab"}, "touch", m.shared("inlab"))
	waitFor(t, "a -pool lab command to run while default is full", func() bool { return m.exists("inlab") })
	explicit := m.adhoc(nil, []string{"-pool", "default"}, "touch", m.shared("indefault"))
	waitFor(t, "an explicit default command to queue", func() bool { return m.waitingForDefault(explicit) })
}

func TestCvfileJobsAreUnchanged(t *testing.T) {
	m := newMachine(t)
	m.pools("default: 1\n")
	m.admission(implicitOn)
	m.holder(nil, nil, "held")
	dir := m.project("all:\n    touch SHARED/cvfile-ran\n")
	id := m.detach(dir, "all")
	waitFor(t, "a cvfile job to run while default is full", func() bool { return m.exists("cvfile-ran") })
	if code, _ := m.wait(dir, id); code != 0 {
		t.Fatalf("cvfile job exited %d", code)
	}
}

func TestCancellingAWaitingJobLeavesTheQueueAtOnce(t *testing.T) {
	m := newMachine(t)
	m.pools("default: 1\n")
	m.admission(implicitOn)
	holder := m.holder(nil, nil, "held")
	id := m.adhoc(nil, nil, "touch", m.shared("cancelled-ran"))
	waitFor(t, "the command to queue", func() bool { return m.waitingForDefault(id) })
	if err := m.cv(t.TempDir(), "-cancel", id).Run(); err != nil {
		t.Fatal(err)
	}
	if state := m.statusState(id); state != "cancelled" {
		t.Fatalf("state after cancel = %q", state)
	}
	// The holder still holds the only slot: a later job still waits.
	later := m.adhoc(nil, nil, "touch", m.shared("later"))
	waitFor(t, "a later job to queue", func() bool { return m.waitingForDefault(later) })
	m.touch("release")
	waitFor(t, "the later job to run", func() bool { return m.exists("later") })
	if m.exists("cancelled-ran") {
		t.Fatal("a cancelled waiting job ran")
	}
	_ = holder
}

func (m *machine) statusState(id string) string {
	f := strings.Fields(m.statusLine(id))
	if len(f) < 2 {
		return ""
	}
	return f[1]
}

func TestCancellingARunningPooledJobFreesItsSlotAtOnce(t *testing.T) {
	m := newMachine(t)
	m.pools("default: 1\n")
	m.admission(implicitOn)
	holder := m.holder(nil, nil, "held")
	next := m.adhoc(nil, nil, "touch", m.shared("next"))
	waitFor(t, "the next job to queue", func() bool { return m.waitingForDefault(next) })
	if err := m.cv(t.TempDir(), "-cancel", holder).Run(); err != nil {
		t.Fatal(err)
	}
	// Well inside a lease term (30s): the slot came back by revocation, not by lapsing.
	waitForWithin(t, 5*time.Second, "the slot to pass to the next job", func() bool { return m.exists("next") })
}
