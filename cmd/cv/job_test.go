// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// detach starts target as a detached job and returns its id.
func detach(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := runCV(dir, append([]string{"-d"}, args...)...).Output()
	if err != nil {
		t.Fatalf("cv -d: %v", err)
	}
	id := strings.TrimSpace(string(out))
	t.Cleanup(func() { runCV(dir, "-cancel", id).Run() })
	return id
}

// jobState returns the STATE column for a job in `cv -status`.
func jobState(t *testing.T, dir, id string) string {
	t.Helper()
	out, err := runCV(dir, "-status").Output()
	if err != nil {
		t.Fatalf("cv -status: %v", err)
	}
	for _, line := range strings.Split(string(out), "\n") {
		if f := strings.Fields(line); len(f) >= 2 && f[0] == id {
			return f[1]
		}
	}
	t.Fatalf("job %s not listed in:\n%s", id, out)
	return ""
}

// waitJob runs `cv -wait id` and returns its exit code.
func waitJob(t *testing.T, dir, id string) int {
	t.Helper()
	cmd := runCV(dir, "-wait", id)
	if err := cmd.Run(); err != nil && cmd.ProcessState == nil {
		t.Fatalf("cv -wait: %v", err)
	}
	return cmd.ProcessState.ExitCode()
}

func jobLog(t *testing.T, dir, id string) string {
	t.Helper()
	out, err := runCV(dir, "-log", id).Output()
	if err != nil {
		t.Fatalf("cv -log: %v", err)
	}
	return string(out)
}

// jobPID returns the process id recorded for a job.
func jobPID(t *testing.T, dir, id string) int {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, ".registry", "jobs", id, "pid"))
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatal(err)
	}
	return pid
}

func processAlive(pid int) bool {
	return syscall.Kill(pid, 0) == nil
}

func TestDetachedJobSurvivesItsCaller(t *testing.T) {
	dir := project(t, `
!slow [once]:
    echo slow-start >> log.txt
    while ! test -f go; do sleep 0.05; done
    echo finished-after-caller-died
`)
	// The caller is a shell in its own process group, standing in for an
	// agent session. It detaches the job and then lingers.
	caller := runCV(dir)
	caller.Path = "/bin/sh"
	caller.Args = []string{"sh", "-c", cvBin + " -d slow > id.txt && sleep 60"}
	caller.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := caller.Start(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the job to start its recipe", func() bool { return logCount(t, dir, "slow-start") == 1 })
	data, err := os.ReadFile(filepath.Join(dir, "id.txt"))
	if err != nil {
		t.Fatal(err)
	}
	id := strings.TrimSpace(string(data))
	t.Cleanup(func() { runCV(dir, "-cancel", id).Run() })

	// Kill the caller and everything in its process group.
	syscall.Kill(-caller.Process.Pid, syscall.SIGKILL)
	caller.Wait()

	if got := jobState(t, dir, id); got != "running" {
		t.Fatalf("after its caller was killed the job is %s, want running", got)
	}
	os.WriteFile(filepath.Join(dir, "go"), nil, 0o644)
	if code := waitJob(t, dir, id); code != 0 {
		t.Fatalf("cv -wait exited %d, want 0\n%s", code, jobLog(t, dir, id))
	}
	if got := jobState(t, dir, id); got != "done" {
		t.Errorf("job is %s, want done", got)
	}
	if log := jobLog(t, dir, id); !strings.Contains(log, "finished-after-caller-died") {
		t.Errorf("log lacks the recipe's output:\n%s", log)
	}
}

func TestWaitExitsWithAFailedJobsStatus(t *testing.T) {
	dir := project(t, `
!bad:
    echo about-to-fail
    exit 7
`)
	id := detach(t, dir, "bad")
	if code := waitJob(t, dir, id); code != 1 {
		t.Fatalf("cv -wait exited %d, want cv's failure status 1", code)
	}
	if got := jobState(t, dir, id); got != "failed" {
		t.Errorf("job is %s, want failed", got)
	}
	if log := jobLog(t, dir, id); !strings.Contains(log, "about-to-fail") || !strings.Contains(log, "exit status 7") {
		t.Errorf("log lacks the recipe output or its exit status:\n%s", log)
	}
}

func TestDetachRefusesAMissingCvfile(t *testing.T) {
	dir := t.TempDir()
	out, err := runCV(dir, "-d", "anything").CombinedOutput()
	if err == nil {
		t.Fatalf("cv -d succeeded without a cvfile:\n%s", out)
	}
	if entries, _ := os.ReadDir(filepath.Join(dir, ".registry", "jobs")); len(entries) != 0 {
		t.Errorf("a job was registered for a run that could not start")
	}
}

func TestCancelStopsTheJobAndItsRecipes(t *testing.T) {
	dir := project(t, `
!slow:
    sleep 60 &
    echo $! > recipe.pid
    wait
`)
	id := detach(t, dir, "slow")
	pidFile := filepath.Join(dir, "recipe.pid")
	waitFor(t, "the recipe to start", func() bool {
		data, _ := os.ReadFile(pidFile)
		return strings.TrimSpace(string(data)) != ""
	})
	data, _ := os.ReadFile(pidFile)
	recipePID, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatal(err)
	}

	if out, err := runCV(dir, "-cancel", id).CombinedOutput(); err != nil {
		t.Fatalf("cv -cancel: %v\n%s", err, out)
	}
	if got := jobState(t, dir, id); got != "cancelled" {
		t.Errorf("job is %s, want cancelled", got)
	}
	waitFor(t, "the recipe's child process to die", func() bool { return !processAlive(recipePID) })
	if code := waitJob(t, dir, id); code == 0 {
		t.Errorf("cv -wait exited 0 for a cancelled job")
	}
}

func TestAProcessLeftBehindByARecipeDoesNotKeepTheJobRunning(t *testing.T) {
	dir := project(t, `
!leaky:
    sleep 60 > /dev/null 2>&1 &
    echo $! > stray.pid
`)
	id := detach(t, dir, "leaky")
	if code := waitJob(t, dir, id); code != 0 {
		t.Fatalf("cv -wait exited %d, want 0\n%s", code, jobLog(t, dir, id))
	}
	data, _ := os.ReadFile(filepath.Join(dir, "stray.pid"))
	stray, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.Kill(stray, syscall.SIGKILL)
	if !processAlive(stray) {
		t.Fatal("the stray process is already gone, so this test proved nothing")
	}
	if got := jobState(t, dir, id); got != "done" {
		t.Errorf("job is %s while a stray process lives, want done", got)
	}
}

func TestResumeFinishesAnInterruptedJob(t *testing.T) {
	if testing.Short() {
		t.Skip("waits for a lease to run out")
	}
	t.Parallel()
	dir := project(t, `
!last [once]: first
    echo last-start >> log.txt
    test -f go || sleep 60
    echo last-done >> log.txt

!first [once]:
    echo first >> log.txt
`)
	id := detach(t, dir, "last")
	waitFor(t, "the second node to start", func() bool { return logCount(t, dir, "last-start") == 1 })

	// Kill the job the way a crash or reboot would: no chance to clean up.
	syscall.Kill(-jobPID(t, dir, id), syscall.SIGKILL)
	waitForWithin(t, leaseTerm+leaseTermSlack, "the job to be seen as interrupted", func() bool { return jobState(t, dir, id) == "interrupted" })
	if code := waitJob(t, dir, id); code == 0 {
		t.Errorf("cv -wait exited 0 for an interrupted job")
	}

	os.WriteFile(filepath.Join(dir, "go"), nil, 0o644)
	out, err := runCV(dir, "-resume").Output()
	if err != nil {
		t.Fatalf("cv -resume: %v", err)
	}
	if got := strings.TrimSpace(string(out)); got != id {
		t.Fatalf("cv -resume restarted %q, want job %s", got, id)
	}
	if code := waitJob(t, dir, id); code != 0 {
		t.Fatalf("resumed job exited %d\n%s", code, jobLog(t, dir, id))
	}
	if got := jobState(t, dir, id); got != "done" {
		t.Errorf("job is %s, want done", got)
	}
	for line, want := range map[string]int{"first": 1, "last-start": 2, "last-done": 1} {
		if got := logCount(t, dir, line); got != want {
			t.Errorf("%q ran %d times, want %d", line, got, want)
		}
	}

	// Nothing is interrupted now, so a second resume starts nothing.
	out, err = runCV(dir, "-resume").Output()
	if err != nil || strings.TrimSpace(string(out)) != "" {
		t.Errorf("second cv -resume: out=%q err=%v, want nothing restarted", out, err)
	}
}

func TestFollowPrintsTheLogUntilTheJobEnds(t *testing.T) {
	dir := project(t, `
!talk:
    echo first-line
    while ! test -f go; do sleep 0.05; done
    echo last-line
`)
	// Serial, so the recipe's output reaches the log as it is written.
	id := detach(t, dir, "-j", "1", "talk")
	follow := runCV(dir, "-follow", id)
	var out strings.Builder
	follow.Stdout = &out
	if err := follow.Start(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the first line to reach the log", func() bool {
		return strings.Contains(jobLog(t, dir, id), "first-line")
	})
	os.WriteFile(filepath.Join(dir, "go"), nil, 0o644)
	if err := follow.Wait(); err != nil {
		t.Fatalf("cv -follow: %v", err)
	}
	if got := out.String(); !strings.Contains(got, "first-line") || !strings.Contains(got, "last-line") {
		t.Errorf("cv -follow printed:\n%s\nwant both lines", got)
	}
}

func TestCleanJobsKeepsUnfinishedWork(t *testing.T) {
	if testing.Short() {
		t.Skip("waits for a lease to run out")
	}
	t.Parallel()
	dir := project(t, `
!quick:
    true

!slow:
    sleep 60
`)
	finished := detach(t, dir, "quick")
	if code := waitJob(t, dir, finished); code != 0 {
		t.Fatalf("quick exited %d", code)
	}
	interrupted := detach(t, dir, "slow")
	waitFor(t, "slow to be running", func() bool { return jobState(t, dir, interrupted) == "running" })
	syscall.Kill(-jobPID(t, dir, interrupted), syscall.SIGKILL)
	waitForWithin(t, leaseTerm+leaseTermSlack, "slow to be interrupted", func() bool { return jobState(t, dir, interrupted) == "interrupted" })

	if out, err := runCV(dir, "-clean-jobs").CombinedOutput(); err != nil {
		t.Fatalf("cv -clean-jobs: %v\n%s", err, out)
	}
	out, _ := runCV(dir, "-status").Output()
	var ids []string
	for _, line := range strings.Split(string(out), "\n")[1:] {
		if f := strings.Fields(line); len(f) > 0 {
			ids = append(ids, f[0])
		}
	}
	if len(ids) != 1 || ids[0] != interrupted {
		t.Errorf("after -clean-jobs the registry lists %v, want only interrupted job %s", ids, interrupted)
	}
}

func TestJobLeaseIsReleasedImmediatelyOnExitAndUsesNoFlockFile(t *testing.T) {
	dir := project(t, `
!quick:
    echo done
`)
	start := time.Now()
	id := detach(t, dir, "quick")
	if code := waitJob(t, dir, id); code != 0 {
		t.Fatalf("cv -wait exited %d", code)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("quick job took %v to settle; expected immediate lease release", elapsed)
	}
	if got := jobState(t, dir, id); got != "done" {
		t.Fatalf("job is %s, want done", got)
	}
	if _, err := os.Stat(filepath.Join(dir, ".registry", "jobs", id, "lock")); err == nil {
		t.Fatalf("unexpected flock lock file exists in job directory")
	}
}

// A label names a job in -status for the people reading the list, the
// way pueue add --label did. It is not passed on to the job's own cv.
func TestALabelNamesTheJobInStatus(t *testing.T) {
	dir := project(t, "")
	id := detach(t, dir, "-label", "nightly build", "--", "true")
	if code := waitJob(t, dir, id); code != 0 {
		t.Fatalf("cv -wait exited %d, want 0\n%s", code, jobLog(t, dir, id))
	}

	out, err := runCV(dir, "-status", "-json").Output()
	if err != nil {
		t.Fatalf("cv -status -json: %v", err)
	}
	var jobs []struct {
		ID    string   `json:"id"`
		Label string   `json:"label"`
		Args  []string `json:"args"`
	}
	if err := json.Unmarshal(out, &jobs); err != nil {
		t.Fatalf("cv -status -json: %v\n%s", err, out)
	}
	if len(jobs) != 1 || jobs[0].ID != id || jobs[0].Label != "nightly build" {
		t.Fatalf("cv -status -json = %s, want job %s labelled %q", out, id, "nightly build")
	}
	if strings.Join(jobs[0].Args, " ") != "-- true" {
		t.Errorf("job args = %q, want the label left out of them", jobs[0].Args)
	}
	table, err := runCV(dir, "-status").Output()
	if err != nil {
		t.Fatalf("cv -status: %v", err)
	}
	if !strings.Contains(string(table), "nightly build") {
		t.Errorf("cv -status does not show the label:\n%s", table)
	}

	if err := runCV(dir, "-label", "x", "--", "true").Run(); err == nil {
		t.Error("cv -label without -d succeeded; a label names only a detached job")
	}
}

// -open never costs the job: with no cvd serving pages, cv -d -open still
// starts the job, says so and prints the page's address, and the job runs
// without the flag. cv -open on its own fails, with the address.
func TestOpenWithoutCvdPrintsTheJobPageAddress(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close() // nothing listens there now

	dir := t.TempDir()
	cmd := runCV(dir, "-d", "-open", "-label", "page", "--", "sh", "-c", "echo ::step only")
	cmd.Env = append(cmd.Env, "CV_MCP_ADDR="+addr)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("cv -d -open: %v\n%s", err, stderr.String())
	}
	id := strings.TrimSpace(string(out))
	url := "http://" + addr + "/jobs/" + id
	if !strings.Contains(stderr.String(), url) || !strings.Contains(stderr.String(), "not serving job pages") {
		t.Errorf("cv -d -open stderr = %q, want it to say cvd is not serving and name %s", stderr.String(), url)
	}
	if code := waitJob(t, dir, id); code != 0 {
		t.Fatalf("the job exited %d, want 0; log:\n%s", code, jobLog(t, dir, id))
	}
	if log := jobLog(t, dir, id); log != "::step only\n" {
		t.Errorf("job log = %q; want only the job's own output", log)
	}

	open := runCV(dir, "-open", id)
	open.Env = append(open.Env, "CV_MCP_ADDR="+addr)
	stderr.Reset()
	open.Stderr = &stderr
	if err := open.Run(); err == nil || open.ProcessState.ExitCode() != 1 {
		t.Errorf("cv -open with no cvd: %v; want exit 1", err)
	}
	if !strings.Contains(stderr.String(), url) {
		t.Errorf("cv -open stderr = %q, want %s", stderr.String(), url)
	}
}
