// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"os"
	"path/filepath"
	"testing"
)

// The daemon can launch a job and then die before answering; cv -d then
// starts the same request locally. Both starts carry the request's
// submission key, and only one may launch. Found by the multi-process
// soak on 2026-12-05: a recipe ran twice at once.
func TestTwoStartsOfOneSubmissionLaunchOneJob(t *testing.T) {
	state := t.TempDir()
	t.Setenv("CV_STATE_HOME", state)
	trueBin, err := filepath.Abs("/usr/bin/true")
	if err != nil {
		t.Fatal(err)
	}
	args := &StartJobArgs{
		Exe:        trueBin,
		Dir:        t.TempDir(),
		Args:       []string{"build"},
		Submission: NewSubmissionKey(),
	}

	first, firstCmd, _, err := startJobProcess(args)
	if err != nil {
		t.Fatal(err)
	}
	if firstCmd == nil {
		t.Fatal("the first start of a submission launched nothing")
	}
	firstCmd.Wait()

	second, secondCmd, _, err := startJobProcess(args)
	if err != nil {
		t.Fatal(err)
	}
	if secondCmd != nil {
		secondCmd.Wait()
		t.Fatalf("the second start of submission launched job %s beside job %s", second.ID, first.ID)
	}
	if second.ID != first.ID {
		t.Fatalf("the second start returned job %s, want the first start's job %s", second.ID, first.ID)
	}

	entries, err := os.ReadDir(filepath.Join(state, "jobs"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("%d job directories after two starts of one submission, want 1", len(entries))
	}
	jobs, err := ListJobs()
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 1 || jobs[0].ID != first.ID {
		t.Fatalf("ListJobs = %v, want only job %s", jobs, first.ID)
	}
}

func TestAJobThatLostItsSubmissionIsNeverListedOrResumed(t *testing.T) {
	state := t.TempDir()
	t.Setenv("CV_STATE_HOME", state)

	// A loser's record, left behind as if its launcher died between
	// writing it and removing it: the key belongs to job 1.
	l, err := OpenLedger("")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.ClaimSubmission("key", "1"); err != nil {
		t.Fatal(err)
	}
	l.Close()
	for _, id := range []string{"1", "2"} {
		dir := filepath.Join(state, "jobs", id)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := writeJSONFile(filepath.Join(dir, "job.json"), &Job{ID: id, Submission: "key"}); err != nil {
			t.Fatal(err)
		}
	}

	jobs, err := ListJobs()
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 1 || jobs[0].ID != "1" {
		t.Fatalf("ListJobs = %v, want only job 1, which owns the key", jobs)
	}
	// Job 1 never ran, so it reads as interrupted and may be resumed.
	// Job 2 must not be, whatever its record says.
	if jobs[0].State != JobInterrupted {
		t.Fatalf("job 1 is %s, want interrupted", jobs[0].State)
	}
	if _, err := JobStatusOf("2"); err == nil {
		t.Fatal("JobStatusOf found job 2, which does not own its submission")
	}
}
