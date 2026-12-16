// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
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
	dir := m.project("!all:\n    touch SHARED/cvfile-ran\n")
	id := m.detach(dir, "all")
	waitFor(t, "a cvfile job to run while default is full", func() bool { return m.exists("cvfile-ran") })
	if code, _ := m.wait(dir, id); code != 0 {
		t.Fatalf("cvfile job exited %d", code)
	}
}

func TestCancellingAWaitingJobEndsItAndItNeverRuns(t *testing.T) {
	m := newMachine(t)
	m.pools("default: 1\n")
	m.admission(implicitOn)
	m.holder(nil, nil, "held")
	id := m.adhoc(nil, nil, "touch", m.shared("cancelled-ran"))
	waitFor(t, "the command to queue", func() bool { return m.waitingForDefault(id) })
	if err := m.cv(t.TempDir(), "-cancel", id).Run(); err != nil {
		t.Fatal(err)
	}
	if state := m.statusState(id); state != "cancelled" {
		t.Fatalf("state after cancel = %q", state)
	}
	m.touch("release")
	time.Sleep(time.Second)
	if m.exists("cancelled-ran") {
		t.Fatal("a cancelled waiting job ran")
	}
}

func (m *machine) statusState(id string) string {
	f := strings.Fields(m.statusLine(id))
	if len(f) < 2 {
		return ""
	}
	return f[1]
}

// --- rework round one: re-entrancy, deadlock detection, the notice, the setting.

// wrappers starts six detached commands that each hold a default slot until
// "go" exists and then run command (a shell fragment given the project
// directory and its number). It returns their ids once all six hold a slot.
func (m *machine) wrappers(env []string, command func(proj string, n int) string) []string {
	m.t.Helper()
	var ids []string
	for n := 0; n < 6; n++ {
		proj := m.project(fmt.Sprintf("!use [pool: default]:\n    touch SHARED/ran%d\n", n))
		script := fmt.Sprintf("touch %s; while [ ! -e %s ]; do sleep 0.05; done; %s",
			m.shared(fmt.Sprintf("held%d", n)), m.shared("go"), command(proj, n))
		ids = append(ids, m.adhoc(env, nil, "sh", "-c", script))
	}
	for n := 0; n < 6; n++ {
		name := fmt.Sprintf("held%d", n)
		waitFor(m.t, name, func() bool { return m.exists(name) })
	}
	return ids
}

// waitBounded is cv -wait with a limit: it reports the job's exit code, or
// ok false when the job had not ended within limit.
func (m *machine) waitBounded(id string, limit time.Duration) (code int, ok bool) {
	cmd := m.cv(m.t.TempDir(), "-wait", id)
	if err := cmd.Start(); err != nil {
		m.t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { cmd.Wait(); close(done) }()
	select {
	case <-done:
		return cmd.ProcessState.ExitCode(), true
	case <-time.After(limit):
		cmd.Process.Kill()
		<-done
		return 0, false
	}
}

func TestWrappersThatRunAForegroundDefaultRuleAllComplete(t *testing.T) {
	m := newMachine(t)
	m.pools("default: 6\n")
	m.admission(implicitOn)
	ids := m.wrappers(nil, func(proj string, n int) string { return "cd " + proj + " && " + cvBin + " use" })
	m.touch("go")
	for n, id := range ids {
		if code, ok := m.waitBounded(id, 30*time.Second); !ok || code != 0 {
			t.Fatalf("wrapper %d (job %s): ended=%v exit %d; the pool is deadlocked\n%s", n, id, ok, code, m.jobLog(id))
		}
		if !m.exists(fmt.Sprintf("ran%d", n)) {
			t.Fatalf("wrapper %d's rule never ran", n)
		}
	}
}

// --- an explicit pool is exactly as on master

func TestAnExplicitPoolHolderStillQueuesItsOwnRules(t *testing.T) {
	m := newMachine(t)
	m.pools("default: 1\n")
	m.admission(implicitOn)
	proj := m.project("!use [pool: default]:\n    touch SHARED/inner\n")
	// The holder asked for default itself; its rule in default queues behind
	// it, as on master. Nothing reuses an explicit holder's slot.
	id := m.adhoc(nil, []string{"-pool", "default"}, "sh", "-c", "cd "+proj+" && "+cvBin+" use")
	time.Sleep(2500 * time.Millisecond)
	if m.exists("inner") {
		t.Fatal("a rule ran under an explicit holder's slot")
	}
	if got := m.jobLog(id); !strings.Contains(got, `waiting for pool "default"`) {
		t.Fatalf("the rule did not queue:\n%s", got)
	}
}

func TestParallelRulesUnderAnImplicitHolderStillQueueOnTheirOwnPool(t *testing.T) {
	m := newMachine(t)
	m.pools("default: 2\nlab: 1\n")
	m.admission(implicitOn)
	a := m.project("!use [pool: lab]:" + exclusiveRecipe)
	b := m.project("!use [pool: lab]:" + exclusiveRecipe)
	id := m.adhoc(nil, nil, "sh", "-c", fmt.Sprintf("(cd %s && %s use) & (cd %s && %s use) & wait", a, cvBin, b, cvBin))
	if code, ok := m.waitBounded(id, 30*time.Second); !ok || code != 0 {
		t.Fatalf("holder: ended=%v exit %d\n%s", ok, code, m.jobLog(id))
	}
	if m.exists("overlap") {
		t.Fatal("two rules in a pool of size 1 ran at once under one holder")
	}
}

func TestOnlyTheHoldersOwnSlotIsPassedDown(t *testing.T) {
	m := newMachine(t)
	m.pools("default: 3\n")
	m.admission(implicitOn)
	parent := m.adhoc(nil, nil, "sh", "-c",
		"echo \"parent:$CV_HELD_LEASES\" > "+m.shared("env")+"; "+cvBin+" -d -wait -no-notify -- sh -c 'echo \"child:$CV_HELD_LEASES\" >> "+m.shared("env")+"'")
	if code, ok := m.waitBounded(parent, 20*time.Second); !ok || code != 0 {
		t.Fatalf("parent: ended=%v exit %d\n%s", ok, code, m.jobLog(parent))
	}
	lines := m.lines("env")
	if len(lines) != 2 || !strings.HasPrefix(lines[0], "parent:default=") || strings.Contains(lines[0], " ") || lines[1] != "child:" {
		t.Fatalf("held leases = %q; want one default entry for the holder and none for its detached child", lines)
	}
}

func TestWithTheSettingOffNothingIsReusedAndNothingIsAnnounced(t *testing.T) {
	m := newMachine(t)
	m.pools("default: 1\n") // no admission.yaml
	proj := m.project("!use [pool: default]:\n    touch SHARED/inner\n")
	id := m.adhoc(nil, []string{"-pool", "default"}, "sh", "-c", "cd "+proj+" && "+cvBin+" use")
	time.Sleep(2 * time.Second)
	if m.exists("inner") {
		t.Fatal("slot reuse is active with the setting off")
	}
	cmd := m.cv(t.TempDir(), "-wait", id)
	stderr := &lockedBuffer{}
	cmd.Stderr = stderr
	cmd.Start()
	time.Sleep(2500 * time.Millisecond)
	cmd.Process.Kill()
	cmd.Wait()
	if strings.Contains(stderr.String(), "waiting for a slot") {
		t.Fatalf("a wait notice with the setting off:\n%s", stderr.String())
	}
	if out, _ := m.cv(t.TempDir(), "-pools").Output(); strings.Contains(string(out), "deadlock") {
		t.Fatalf("the diagnostic is active with the setting off:\n%s", out)
	}
}

func TestAnExplicitlyPooledJobGetsNoWaitNotice(t *testing.T) {
	m := newMachine(t)
	m.pools("default: 1\n")
	m.admission(implicitOn)
	m.holder(nil, nil, "held")
	cmd := m.cv(t.TempDir(), "-d", "-wait", "-no-notify", "-pool", "default", "--", "touch", m.shared("explicit"))
	stderr := &lockedBuffer{}
	cmd.Stderr = stderr
	cmd.Start()
	time.Sleep(2500 * time.Millisecond)
	m.touch("release")
	cmd.Wait()
	if strings.Contains(stderr.String(), "waiting for a slot") {
		t.Fatalf("an explicit -pool job got the implicit pool's notice:\n%s", stderr.String())
	}
}

// --- the diagnostic names a possible deadlock and never acts on it

func (m *machine) poolsText() string {
	out, _ := m.cv(m.t.TempDir(), "-pools").Output()
	return string(out)
}

func TestAScrubbedForegroundChildIsFlaggedNotFailed(t *testing.T) {
	m := newMachine(t)
	m.pools("default: 6\n")
	m.admission(implicitOn)
	env := []string{"CV_DEADLOCK_AFTER=2s"}
	ids := m.wrappers(env, func(proj string, n int) string {
		return "cd " + proj + " && env -u CV_HELD_LEASES -u CV_JOB_ID " + cvBin + " use"
	})
	m.touch("go")
	m.checkFlaggedNotFailed(ids, env)
}

func TestAScrubbedDetachedChildIsFlaggedNotFailed(t *testing.T) {
	m := newMachine(t)
	m.pools("default: 6\n")
	m.admission(implicitOn)
	env := []string{"CV_DEADLOCK_AFTER=2s"}
	ids := m.wrappers(env, func(proj string, n int) string {
		return "env -u CV_HELD_LEASES -u CV_JOB_ID " + cvBin + " -d -wait -no-notify -- sh -c 'cd " + proj + " && " + cvBin + " use'"
	})
	m.touch("go")
	m.checkFlaggedNotFailed(ids, env)
	// The detached children outlive their cancelled wrappers: once the
	// pool is free they run, and the test ends when every job has ended.
	for n := range ids {
		name := fmt.Sprintf("ran%d", n)
		waitForWithin(t, time.Minute, "the freed child to run "+name, func() bool { return m.exists(name) })
	}
	waitForWithin(t, time.Minute, "every job to end", func() bool {
		out, err := m.cv(t.TempDir(), "-status", "-json").Output()
		return err == nil && !strings.Contains(string(out), `"state": "running"`)
	})
}

// checkFlaggedNotFailed waits for the cycle to be named, then checks that
// the pool, cv -status, and the JSON say so, that no job failed, and that
// clearing the cycle by cancelling a holder lets the rest finish.
func (m *machine) checkFlaggedNotFailed(ids []string, env []string) {
	m.t.Helper()
	withEnv := func(args ...string) *exec.Cmd {
		cmd := m.cv(m.t.TempDir(), args...)
		cmd.Env = append(cmd.Env, env...)
		return cmd
	}
	waitForWithin(m.t, 30*time.Second, "cv -pools to flag the pool", func() bool {
		out, _ := withEnv("-pools").Output()
		return strings.Contains(string(out), `pool "default" may be deadlocked`)
	})
	out, _ := withEnv("-pools").Output()
	if !strings.Contains(string(out), "Holders: job ") || !strings.Contains(string(out), "Waiters: ") || !strings.Contains(string(out), "Nothing has been stopped") {
		m.t.Fatalf("the finding does not name holders and waiters:\n%s", out)
	}
	if js, _ := withEnv("-pools", "-json").Output(); !strings.Contains(string(js), "possible_deadlock") {
		m.t.Fatalf("-pools -json carries no finding:\n%s", js)
	}
	if st, _ := withEnv("-status").Output(); !strings.Contains(string(st), "may be deadlocked") {
		m.t.Fatalf("-status carries no finding:\n%s", st)
	}
	if detail, _ := withEnv("-status", ids[0]).Output(); !strings.Contains(string(detail), "note:") {
		m.t.Fatalf("-status ID shows no note:\n%s", detail)
	}
	// Nothing was failed, cancelled or stopped: every wrapper still runs.
	time.Sleep(3 * time.Second)
	for _, id := range ids {
		if state := m.statusState(id); state != "running" {
			m.t.Fatalf("job %s is %s; the diagnostic must not act\n%s", id, state, m.jobLog(id))
		}
	}
	for _, id := range ids {
		if strings.Contains(m.jobLog(id), "deadlocked") {
			m.t.Fatalf("job %s's log carries a failure naming a deadlock:\n%s", id, m.jobLog(id))
		}
	}
	// A person clears it: cancel every wrapper, and the pool is free again.
	for _, id := range ids {
		m.cv(m.t.TempDir(), "-cancel", id).Run()
	}
}

func TestHoldersThatSubmitWithoutWaitingLoseNothing(t *testing.T) {
	m := newMachine(t)
	m.pools("default: 6\n")
	m.admission(implicitOn)
	env := []string{"CV_DEADLOCK_AFTER=1s"}
	// Each holder submits a child with the holder's identity scrubbed and
	// carries on without waiting for it.
	ids := m.wrappers(env, func(proj string, n int) string {
		return fmt.Sprintf("env -u CV_JOB_ID -u CV_HELD_LEASES %s -d -no-notify -- touch %s; sleep 4",
			cvBin, m.shared(fmt.Sprintf("child%d", n)))
	})
	m.touch("go")
	for n, id := range ids {
		if code, ok := m.waitBounded(id, 40*time.Second); !ok || code != 0 {
			t.Fatalf("holder %d: ended=%v exit %d\n%s", n, ok, code, m.jobLog(id))
		}
	}
	for n := 0; n < 6; n++ {
		name := fmt.Sprintf("child%d", n)
		waitFor(t, name, func() bool { return m.exists(name) })
	}
	out, _ := m.cv(t.TempDir(), "-status", "-json").Output()
	var jobs []struct {
		ID       string `json:"id"`
		State    string `json:"state"`
		ExitCode int    `json:"exit_code"`
	}
	if err := json.Unmarshal(out, &jobs); err != nil {
		t.Fatal(err)
	}
	for _, j := range jobs {
		waitFor(t, "job "+j.ID+" to end", func() bool { return m.statusState(j.ID) == "done" })
	}
}

func TestABusyPoolIsNotFlagged(t *testing.T) {
	m := newMachine(t)
	m.pools("default: 2\n")
	m.admission(implicitOn)
	env := []string{"CV_DEADLOCK_AFTER=1s"}
	// Two holders that run ordinary commands for longer than the bound,
	// and a third job that simply waits behind them.
	m.holder(env, nil, "h1")
	m.adhoc(env, nil, "sh", "-c", "touch "+m.shared("h2")+"; sleep 4")
	waitFor(t, "h2", func() bool { return m.exists("h2") })
	third := m.adhoc(env, nil, "touch", m.shared("third"))
	waitFor(t, "the third job to queue", func() bool { return m.waitingForDefault(third) })
	time.Sleep(3 * time.Second)
	cmd := m.cv(t.TempDir(), "-pools")
	cmd.Env = append(cmd.Env, env...)
	out, _ := cmd.Output()
	if strings.Contains(string(out), "deadlock") {
		t.Fatalf("an ordinary busy pool was flagged:\n%s", out)
	}
	m.touch("release")
	waitFor(t, "the third job to run", func() bool { return m.exists("third") })
}

// lockedBuffer is a stderr the test reads while the command still writes it.
type lockedBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestACallerHearsOnceThatItsJobIsWaiting(t *testing.T) {
	m := newMachine(t)
	m.pools("default: 1\n")
	m.admission(implicitOn)
	m.holder(nil, nil, "held")
	cmd := m.cv(t.TempDir(), "-d", "-wait", "-no-notify", "--", "touch", m.shared("noticed"))
	stderr := &lockedBuffer{}
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the notice", func() bool { return strings.Contains(stderr.String(), "waiting for a slot") })
	time.Sleep(1500 * time.Millisecond)
	m.touch("release")
	if err := cmd.Wait(); err != nil {
		t.Fatalf("cv -d -wait: %v\n%s", err, stderr.String())
	}
	if n := strings.Count(stderr.String(), "waiting for a slot"); n != 1 {
		t.Fatalf("%d notices, want exactly one:\n%s", n, stderr.String())
	}
	if !strings.Contains(stderr.String(), "is waiting for a slot in pool default (1 of 1 in use); cv -wait ") {
		t.Fatalf("notice has the wrong form:\n%s", stderr.String())
	}
}

func TestOnlyTheValueDefaultSwitchesTheSettingOn(t *testing.T) {
	m := newMachine(t)
	m.pools("default: 1\nlab: 1\n")
	for _, value := range []string{"def", "lab"} {
		m.admission("implicit_pool: " + value + "\n")
		m.holder(nil, []string{"-pool", "default"}, "held-"+value)
		id := m.adhoc(nil, nil, "touch", m.shared("ran-"+value))
		waitFor(t, "an unpooled job to run beside a full default pool", func() bool { return m.exists("ran-" + value) })
		if log := m.jobLog(id); !strings.Contains(log, "implicit pool ignored") {
			t.Fatalf("implicit_pool: %s ran unpooled without a warning in the log:\n%s", value, log)
		}
		m.touch("release")
		m.cv(t.TempDir(), "-cancel", id).Run()
		time.Sleep(300 * time.Millisecond)
		os.Remove(m.shared("release"))
	}
}

func TestPoolsShowHowLongEachHolderHasHeldItsSlot(t *testing.T) {
	m := newMachine(t)
	m.pools("default: 1\n")
	m.admission(implicitOn)
	m.holder(nil, nil, "held")
	time.Sleep(1200 * time.Millisecond)
	out, err := m.cv(t.TempDir(), "-pools", "-json").Output()
	if err != nil {
		t.Fatal(err)
	}
	var pools []struct {
		Holders []struct {
			HeldMS int64 `json:"held_ms"`
		} `json:"holders"`
	}
	if err := json.Unmarshal(out, &pools); err != nil || len(pools) == 0 || len(pools[0].Holders) != 1 {
		t.Fatalf("pools json: %v\n%s", err, out)
	}
	if got := pools[0].Holders[0].HeldMS; got < 1000 || got > 20000 {
		t.Fatalf("held_ms = %d, want about 1200", got)
	}
	text, _ := m.cv(t.TempDir(), "-pools").Output()
	if !strings.Contains(string(text), "held 1s") {
		t.Fatalf("text output shows no hold time:\n%s", text)
	}
}
