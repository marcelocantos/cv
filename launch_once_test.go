// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"
)

// buildCV builds the cv command, so a job runs as it does in use: it
// adopts its lease, writes its result and sends its notice.
func buildCV(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "cv")
	if out, err := goBuild(bin, "./cmd/cv"); err != nil {
		t.Fatalf("building cv: %v\n%s", err, out)
	}
	return bin
}

// goBuild builds pkg to out, once more if the first build lost files from
// the shared Go build cache: another process clearing the cache
// (`go clean -cache`) mid-build is not a defect of the code under test.
func goBuild(out, pkg string) ([]byte, error) {
	b, err := exec.Command("go", "build", "-o", out, pkg).CombinedOutput()
	if err != nil && bytes.Contains(b, []byte("go-build")) && bytes.Contains(b, []byte("no such file or directory")) {
		b, err = exec.Command("go", "build", "-o", out, pkg).CombinedOutput()
	}
	return b, err
}

// dieAfterClaiming starts args as a launcher that stops dead between
// claiming the submission and launching the job. That leaves on disk and
// in the ledger what a SIGKILL there leaves: nothing runs after the claim
// in startJobProcess, so no deferred call tidies anything up.
func dieAfterClaiming(t *testing.T, args *StartJobArgs) {
	t.Helper()
	afterSubmissionClaimed = func() { runtime.Goexit() }
	defer func() { afterSubmissionClaimed = nil }()
	finished := make(chan bool)
	go func() {
		returned := false
		defer func() { finished <- returned }()
		startJobProcess(args)
		returned = true
	}()
	if <-finished {
		t.Fatal("the launcher returned; it was meant to die after claiming")
	}
}

// onlyJob returns the one job in the registry.
func onlyJob(t *testing.T) *JobStatus {
	t.Helper()
	jobs, err := ListJobs()
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 1 {
		t.Fatalf("%d jobs listed, want 1", len(jobs))
	}
	return jobs[0]
}

func launchesOf(t *testing.T, id string) int {
	t.Helper()
	l, err := OpenLedger("")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	n, err := l.Launches(jobPool(id))
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// The acceptance of 🎯T6.10: a launcher dies after claiming a job's
// submission and before starting it, and the client's cv -wait still
// ends with the job's real result, and the job's notice is sent with it.
func TestAWaiterStartsAJobWhoseLauncherDiedAfterClaimingIt(t *testing.T) {
	cv := buildCV(t)
	t.Setenv("CV_STATE_HOME", t.TempDir())

	var mu sync.Mutex
	var notices []JobNoticePayload
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var p JobNoticePayload
		if err := json.NewDecoder(r.Body).Decode(&p); err == nil {
			mu.Lock()
			notices = append(notices, p)
			mu.Unlock()
		}
	}))
	defer hook.Close()

	dieAfterClaiming(t, &StartJobArgs{
		Exe:        cv,
		Dir:        t.TempDir(),
		Args:       []string{"--", "sh", "-c", "exit 7"},
		Env:        os.Environ(),
		Notify:     &NotifySpec{Kind: NotifyWebhook, Target: hook.URL},
		Submission: NewSubmissionKey(),
	})
	job := onlyJob(t)
	if n := launchesOf(t, job.ID); n != 0 {
		t.Fatalf("job %s has %d launches before anyone finished its launch, want 0", job.ID, n)
	}

	st, err := WaitJob(cv, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if st.State != JobFailed || st.ExitCode != 7 {
		t.Fatalf("cv -wait on the job ended %s (exit %d), want its real result: failed, exit 7", st.State, st.ExitCode)
	}
	if n := launchesOf(t, job.ID); n != 1 {
		t.Fatalf("job %s launched %d times, want 1", job.ID, n)
	}
	// The job's process sends its notice as it exits, which can be just
	// after the wait has seen the job end: give it a moment.
	var got []JobNoticePayload
	for deadline := time.Now().Add(testWaitLimit); ; time.Sleep(50 * time.Millisecond) {
		mu.Lock()
		got = slices.Clone(notices)
		mu.Unlock()
		if len(got) > 0 || time.Now().After(deadline) {
			break
		}
	}
	time.Sleep(200 * time.Millisecond) // a second notice would be a bug: let one show
	mu.Lock()
	got = slices.Clone(notices)
	mu.Unlock()
	if len(got) != 1 || got[0].ExitCode != 7 || got[0].JobID != job.ID {
		t.Fatalf("notices = %+v, want one for job %s with exit 7", got, job.ID)
	}
}

// The other way the job gets started: cv -d retries the request locally
// when the daemon dies on it, and the retry, finding the key taken by a
// job nobody started, starts that job.
func TestARetriedStartLaunchesTheJobItsFirstLauncherClaimed(t *testing.T) {
	cv := buildCV(t)
	t.Setenv("CV_STATE_HOME", t.TempDir())
	args := &StartJobArgs{
		Exe:        cv,
		Dir:        t.TempDir(),
		Args:       []string{"--", "true"},
		Env:        os.Environ(),
		Submission: NewSubmissionKey(),
	}
	dieAfterClaiming(t, args)
	claimed := onlyJob(t)

	job, cmd, _, err := startTestJob(t, args)
	if err != nil {
		t.Fatal(err)
	}
	if job.ID != claimed.ID {
		t.Fatalf("the retry returned job %s, want job %s, which owns the key", job.ID, claimed.ID)
	}
	if cmd == nil {
		t.Fatalf("the retry did not start job %s, which nobody had started", job.ID)
	}
	cmd.Wait()
	st, err := WaitJob(cv, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if st.State != JobDone {
		t.Fatalf("job %s ended %s, want done", job.ID, st.State)
	}
	if n := launchesOf(t, job.ID); n != 1 {
		t.Fatalf("job %s launched %d times, want 1", job.ID, n)
	}
}

// Everyone who may start a never-started job tries at once: client
// retries, waiters, cv -resume and the daemon's resume on start. The
// ledger lets exactly one launch.
func TestANeverStartedJobIsLaunchedByExactlyOneOfItsRescuers(t *testing.T) {
	cv := buildCV(t)
	t.Setenv("CV_STATE_HOME", t.TempDir())
	args := &StartJobArgs{
		Exe:        cv,
		Dir:        t.TempDir(),
		Args:       []string{"--", "sleep", "1"},
		Env:        os.Environ(),
		Submission: NewSubmissionKey(),
	}
	dieAfterClaiming(t, args)
	id := onlyJob(t).ID

	const each = 4
	var mu sync.Mutex
	var started []*exec.Cmd
	var failures []error
	record := func(cmd *exec.Cmd, err error) {
		mu.Lock()
		defer mu.Unlock()
		if cmd != nil {
			started = append(started, cmd)
		}
		if err != nil {
			failures = append(failures, err)
		}
	}
	var wg sync.WaitGroup
	gate := make(chan struct{})
	for range each {
		wg.Add(3)
		go func() { // a client retrying its request
			defer wg.Done()
			<-gate
			_, cmd, _, err := startTestJob(t, args)
			record(cmd, err)
		}()
		go func() { // a waiter, or a second retry finding the key taken
			defer wg.Done()
			<-gate
			_, cmd, _, err := launchNeverStarted(cv, id, false)
			record(cmd, err)
		}()
		go func() { // cv -resume, or the daemon starting up
			defer wg.Done()
			<-gate
			resumed, err := resumeInterruptedProcesses(cv, false, nil)
			for _, r := range resumed {
				record(r.cmd, nil)
			}
			record(nil, err)
		}()
	}
	close(gate)
	wg.Wait()
	for _, c := range started {
		c.Wait()
	}
	for _, err := range failures {
		t.Errorf("a rescuer failed: %v", err)
	}
	if len(started) != 1 {
		t.Fatalf("%d rescuers launched job %s, want exactly 1", len(started), id)
	}
	if n := launchesOf(t, id); n != 1 {
		t.Fatalf("the ledger has %d launches of job %s, want 1", n, id)
	}
}

// One after the other is no safer than at once: a resumer that counted
// the job's launches before another resumer started and finished it must
// not start it again.
func TestALauncherThatCountedTooEarlyDoesNotStartTheJobAgain(t *testing.T) {
	cv := buildCV(t)
	t.Setenv("CV_STATE_HOME", t.TempDir())
	args := &StartJobArgs{
		Exe:        cv,
		Dir:        t.TempDir(),
		Args:       []string{"--", "true"},
		Env:        os.Environ(),
		Submission: NewSubmissionKey(),
	}
	dieAfterClaiming(t, args)
	st := onlyJob(t)
	dir := filepath.Join(os.Getenv("CV_STATE_HOME"), "jobs", st.ID)

	// The early resumer has counted no launches and decided on attempt 1.
	// Meanwhile a waiter starts the job, and it runs to the end.
	waited, err := WaitJob(cv, st.ID)
	if err != nil {
		t.Fatal(err)
	}
	if waited.State != JobDone {
		t.Fatalf("job %s ended %s, want done", st.ID, waited.State)
	}

	job := st.Job
	cmd, _, err := launchJobProcess(cv, dir, &job, 1)
	if cmd != nil {
		cmd.Wait()
	}
	if !errors.Is(err, errAttemptTaken) {
		t.Fatalf("the late attempt 1 got %v, want errAttemptTaken", err)
	}
	if n := launchesOf(t, st.ID); n != 1 {
		t.Fatalf("job %s launched %d times, want 1", st.ID, n)
	}
}

// The ledger's half of the rule, alone: a claim that names its attempt
// succeeds only as the pool's attempt-th lease.
func TestAClaimNamingItsAttemptIsACompareAndSet(t *testing.T) {
	t.Setenv("CV_STATE_HOME", t.TempDir())
	l, err := OpenLedger("")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	pool := jobPool("9")

	if _, err := l.ClaimImmediate(&LeaseRequest{Pool: pool, Attempt: 2}); !errors.Is(err, errAttemptTaken) {
		t.Fatalf("attempt 2 of a never-launched job got %v, want errAttemptTaken", err)
	}
	first, err := l.ClaimImmediate(&LeaseRequest{Pool: pool, Attempt: 1})
	if err != nil {
		t.Fatal(err)
	}
	if err := l.End(first); err != nil {
		t.Fatal(err)
	}
	if _, err := l.ClaimImmediate(&LeaseRequest{Pool: pool, Attempt: 1}); !errors.Is(err, errAttemptTaken) {
		t.Fatalf("a second attempt 1 got %v, want errAttemptTaken", err)
	}
	if _, err := l.ClaimImmediate(&LeaseRequest{Pool: pool, Attempt: 2}); err != nil {
		t.Fatalf("attempt 2 after attempt 1 ended: %v", err)
	}
	if n, err := l.Launches(pool); err != nil || n != 2 {
		t.Fatalf("Launches = %d, %v; want 2", n, err)
	}
}

// A resume of interrupted jobs decides from a list that may be stale by
// the time it acts. A job the list showed interrupted, but which another
// process has since started and finished, is left alone, not run again.
func TestResumingInterruptedJobsSkipsOneThatHasSinceFinished(t *testing.T) {
	cv := buildCV(t)
	t.Setenv("CV_STATE_HOME", t.TempDir())
	dieAfterClaiming(t, &StartJobArgs{
		Exe:        cv,
		Dir:        t.TempDir(),
		Args:       []string{"--", "true"},
		Env:        os.Environ(),
		Submission: NewSubmissionKey(),
	})
	st := onlyJob(t)
	if st.State != JobInterrupted {
		t.Fatalf("the never-started job is %s, want interrupted", st.State)
	}

	// The list above is now stale: a waiter starts the job and it ends.
	if done, err := WaitJob(cv, st.ID); err != nil || done.State != JobDone {
		t.Fatalf("WaitJob = %v, %v; want done", done, err)
	}

	cmd, _, err := resumeJobProcess(cv, st.ID, true, false)
	if cmd != nil {
		cmd.Wait()
		t.Fatalf("the resume started job %s again after it had finished", st.ID)
	}
	if !errors.Is(err, errJobNotInterrupted) {
		t.Fatalf("the resume got %v, want errJobNotInterrupted", err)
	}
	if n := launchesOf(t, st.ID); n != 1 {
		t.Fatalf("job %s launched %d times, want 1", st.ID, n)
	}
}
