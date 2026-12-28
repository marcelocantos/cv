// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

// startTestJob owns the worker until test cleanup, including a later resume.
// Tests may clean, replace or deliberately corrupt their registry after a job
// ends. Never cancel a replacement that happens to have the same number.
func startTestJob(t *testing.T, args *StartJobArgs) (*Job, *exec.Cmd, int64, error) {
	t.Helper()
	job, cmd, lease, err := startJobProcess(args)
	if err == nil && cmd != nil {
		t.Cleanup(func() {
			st, err := jobStatusOf(job.ID, false)
			if err == nil && st.UID == job.UID && st.State == JobRunning {
				if err := CancelJob(job.ID); err != nil {
					if now, e := JobStatusOf(job.ID); e != nil || now.State == JobRunning {
						t.Errorf("cleaning up job %s: %v", job.ID, err)
					}
				}
			}
		})
	}
	return job, cmd, lease, err
}

func detachedTestJob(t *testing.T, args *StartJobArgs) (*Job, error) {
	job, cmd, _, err := startTestJob(t, args)
	if cmd != nil {
		go cmd.Wait()
	}
	return job, err
}

func TestCleanupStopsAnUnfinishedJob(t *testing.T) {
	cv := buildCV(t)
	t.Setenv("CV_STATE_HOME", t.TempDir())
	for _, resume := range []bool{false, true} {
		dir := t.TempDir()
		var job *Job
		// Independent backstop if the cleanup under test regresses.
		t.Cleanup(func() {
			if job != nil {
				if st, err := JobStatusOf(job.ID); err == nil && st.State == JobRunning {
					end(t, cv, dir, job.ID, 0)
				}
			}
		})
		t.Run("leave-running", func(t *testing.T) {
			job = gatedJob(t, cv, dir, "", false)
			if resume {
				end(t, cv, dir, job.ID, 3)
				if err := os.Remove(filepath.Join(dir, "go")); err != nil {
					t.Fatal(err)
				}
				if err := ResumeJob(cv, job.ID, false); err != nil {
					t.Fatal(err)
				}
			}
			if st, err := JobStatusOf(job.ID); err != nil || st.State != JobRunning {
				t.Fatalf("expected live worker before cleanup: %v", err)
			}
		})
		if job == nil {
			t.FailNow()
		}
		if st, err := JobStatusOf(job.ID); err != nil || st.State != JobCancelled {
			t.Fatalf("cleanup did not cancel job %s (resume=%v, err=%v)", job.ID, resume, err)
		}
	}
}

// gatedJob starts a real job that runs until the file "go" appears in its
// directory, and then exits with the number written in it.
func gatedJob(t *testing.T, cv, dir, label string, submission bool) *Job {
	t.Helper()
	args := gated(cv, dir, label)
	if submission {
		args.Submission = NewSubmissionKey()
	}
	job, err := detachedTestJob(t, args)
	if err != nil {
		t.Fatal(err)
	}
	return job
}

// end lets a gatedJob exit with code, and waits for it.
func end(t *testing.T, cv, dir, id string, code int) *JobStatus {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "go"), []byte(strconv.Itoa(code)), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := WaitJob(cv, id)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// cv -clean-jobs removes the directories of ended jobs. The next job must
// not get one of their ids: the ledger keeps every launch for good, so a
// job under a used id was taken for already launched and never ran, and
// whoever waited on the id was told how the old job ended.
func TestAJobIDIsNeverGivenTwice(t *testing.T) {
	cv := buildCV(t)
	t.Setenv("CV_STATE_HOME", t.TempDir())
	for _, submission := range []bool{false, true} {
		dir := t.TempDir()
		first := gatedJob(t, cv, dir, "first", submission)
		if st := end(t, cv, dir, first.ID, 0); st.State != JobDone {
			t.Fatalf("job %s ended %s, want done", first.ID, st.State)
		}
		if err := RemoveJob(first.ID); err != nil {
			t.Fatal(err)
		}

		dir = t.TempDir()
		second := gatedJob(t, cv, dir, "second", submission)
		if second.ID == first.ID {
			t.Fatalf("the job started after job %s was cleaned was given its id", first.ID)
		}
		if a, b := mustUint(t, first.ID), mustUint(t, second.ID); b <= a {
			t.Fatalf("job %d was started after job %d", b, a)
		}
		// It ran, as itself: a job taken for the old one is "done" without
		// having started.
		if st := end(t, cv, dir, second.ID, 7); st.State != JobFailed || st.ExitCode != 7 {
			t.Fatalf("job %s ended %s (exit %d), want its own result: failed, exit 7", second.ID, st.State, st.ExitCode)
		}
		if n := launchesOf(t, second.ID); n != 1 {
			t.Fatalf("job %s launched %d times, want 1", second.ID, n)
		}
	}
}

func mustUint(t *testing.T, s string) uint64 {
	t.Helper()
	n, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// factOf is the fact a look found for a job, or ok false.
func factOf(facts []JobFact, id string) (JobFact, bool) {
	for _, f := range facts {
		if strconv.FormatInt(f.ID, 10) == id {
			return f, true
		}
	}
	return JobFact{}, false
}

// The watch through a job's whole life, with real jobs: each look says what
// cv itself says, whatever happened between the looks.
func TestTheJobWatchSaysWhereEveryJobStands(t *testing.T) {
	cv := buildCV(t)
	t.Setenv("CV_STATE_HOME", t.TempDir())
	home, err := JobsHome()
	if err != nil {
		t.Fatal(err)
	}
	_ = home
	w := newTestWatcher(t)
	look := func() []JobFact {
		t.Helper()
		facts, _ := w.sees(t)
		return facts
	}
	want := func(facts []JobFact, id string, state JobState, attempt, exit int) JobFact {
		t.Helper()
		f, ok := factOf(facts, id)
		if !ok {
			t.Fatalf("the watch has no job %s; it has %+v", id, facts)
		}
		if f.State != state || f.Attempt != attempt || f.ExitCode != exit {
			t.Fatalf("the watch says job %s is %s, attempt %d, exit %d; want %s, attempt %d, exit %d",
				id, f.State, f.Attempt, f.ExitCode, state, attempt, exit)
		}
		return f
	}

	if facts := look(); len(facts) != 0 {
		t.Fatalf("with no jobs the watch has %+v", facts)
	}

	dir := t.TempDir()
	job := gatedJob(t, cv, dir, "gate", true)
	running := want(look(), job.ID, JobRunning, 1, 0)
	if running.Label != "gate" || running.Created == 0 || running.Finished != 0 || running.UID == "" {
		t.Fatalf("a running job's fact is %+v", running)
	}
	end(t, cv, dir, job.ID, 3)
	failed := want(look(), job.ID, JobFailed, 1, 3)
	if failed.Finished == 0 || failed.UID != running.UID {
		t.Fatalf("an ended job's fact is %+v; it was %+v while running", failed, running)
	}
	// A look with nothing changed says the same, from what it remembers.
	if again := want(look(), job.ID, JobFailed, 1, 3); again != failed {
		t.Fatalf("a second look says %+v, the first said %+v", again, failed)
	}

	// A resume of an ended job is a new attempt of the same job: the watch
	// must not keep saying how the first one ended.
	if err := os.Remove(filepath.Join(dir, "go")); err != nil {
		t.Fatal(err)
	}
	if err := ResumeJob(cv, job.ID, false); err != nil {
		t.Fatal(err)
	}
	if resumed := want(look(), job.ID, JobRunning, 2, 0); resumed.UID != running.UID || resumed.Finished != 0 {
		t.Fatalf("a resumed job's fact is %+v; it was %+v on its first attempt", resumed, running)
	}
	end(t, cv, dir, job.ID, 0)
	want(look(), job.ID, JobDone, 2, 0)

	// A second job while the first is remembered, and a job nobody has
	// started: the watch says it is there and starts nothing.
	dir2 := t.TempDir()
	other := gatedJob(t, cv, dir2, "", false)
	if f := want(look(), other.ID, JobRunning, 1, 0); f.UID == running.UID {
		t.Fatalf("jobs %s and %s have the same uid %q", job.ID, other.ID, f.UID)
	}
	dieAfterClaiming(t, &StartJobArgs{Exe: cv, Dir: t.TempDir(), Args: []string{"--", "true"}, Env: os.Environ(), Submission: NewSubmissionKey()})
	jobs, err := listJobs(false)
	if err != nil {
		t.Fatal(err)
	}
	unstarted := jobs[len(jobs)-1].ID
	facts := look()
	want(facts, unstarted, jobUnstarted, 0, 0)
	want(facts, job.ID, JobDone, 2, 0)
	if n := launchesOf(t, unstarted); n != 0 {
		t.Fatalf("after a look, job %s has %d launches: the watch started it", unstarted, n)
	}

	// A directory with no record yet is not a job, and is one as soon as
	// its record is there, however many looks came between.
	bare := strconv.FormatUint(mustUint(t, unstarted)+5, 10)
	if err := os.Mkdir(filepath.Join(home, bare), 0o700); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if _, ok := factOf(look(), bare); ok {
			t.Fatalf("the watch has job %s, which has no record", bare)
		}
	}
	if err := writeJSONFile(filepath.Join(home, bare, "job.json"), &Job{ID: bare, Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	want(look(), bare, jobUnstarted, 0, 0)

	// A job whose record is removed is gone from the next look, and the
	// others stand.
	end(t, cv, dir2, other.ID, 0)
	if err := RemoveJob(job.ID); err != nil {
		t.Fatal(err)
	}
	facts = look()
	if _, ok := factOf(facts, job.ID); ok {
		t.Fatalf("the watch still has job %s, whose record was removed", job.ID)
	}
	want(facts, other.ID, JobDone, 1, 0)
}

// The watch as cv -watch-jobs writes it: every job on the first line and
// after each change, and between them lines that say only when.
func TestWatchJobsWritesALineAtEveryLook(t *testing.T) {
	cv := buildCV(t)
	t.Setenv("CV_STATE_HOME", t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r, wr := io.Pipe()
	stopped := make(chan error, 1)
	go func() { stopped <- watchJobs(ctx, wr, 10*time.Millisecond, time.Hour) }()
	lines := bufio.NewReader(r)
	next := func() JobSighting {
		t.Helper()
		text, err := lines.ReadBytes('\n')
		if err != nil {
			t.Fatal(err)
		}
		var s JobSighting
		if err := json.Unmarshal(text, &s); err != nil {
			t.Fatalf("line %q: %v", text, err)
		}
		if s.Error != "" {
			t.Fatalf("the watch could not look: %s", s.Error)
		}
		return s
	}
	// until reads lines until one carries the single job in state.
	// A look can report the record while it is still unstarted: preparing
	// the launch environment happens before the attempt is recorded, and
	// that window is visible on a slow runner. The first line that merely
	// lists the job is not yet "the job started".
	until := func(what string, state JobState) JobSighting {
		t.Helper()
		for deadline := time.Now().Add(testWaitLimit); time.Now().Before(deadline); {
			s := next()
			if s.Jobs != nil && len(*s.Jobs) == 1 && (*s.Jobs)[0].State == state {
				return s
			}
		}
		t.Fatalf("no line showed the job %s after %s", state, what)
		return JobSighting{}
	}

	first := next()
	if first.Jobs == nil || len(*first.Jobs) != 0 || first.At == 0 {
		t.Fatalf("the first line is %+v, want every job (none) and a time", first)
	}
	if quiet := next(); quiet.Jobs != nil || quiet.At < first.At {
		t.Fatalf("with nothing changed the next line is %+v", quiet)
	}

	dir := t.TempDir()
	job := gatedJob(t, cv, dir, "", false)
	until("a job started", JobRunning)
	end(t, cv, dir, job.ID, 0)
	until("the job ended", JobDone)

	cancel()
	go io.Copy(io.Discard, r)
	if err := <-stopped; err != nil {
		t.Fatalf("the watch ended with %v", err)
	}
}
