// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package cv

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestRedactionWaitsForResume(t *testing.T) {
	t.Setenv("CV_STATE_HOME", t.TempDir())
	dieAfterClaiming(t, &StartJobArgs{Dir: t.TempDir(), Args: []string{"--", "true"}, Submission: NewSubmissionKey()})
	st := onlyJob(t)
	dir, err := jobDir(st.ID)
	if err != nil {
		t.Fatal(err)
	}
	job := st.Job
	job.Env = []string{"API_TOKEN=canary-lock"}
	if err := writeJSONFile(filepath.Join(dir, "job.json"), &job); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(filepath.Join(dir, "record.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := RedactJobRecords(); done <- err }()
	select {
	case err := <-done:
		t.Fatalf("redaction did not wait for the record lock: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	job.Label = "resumed"
	if err := writeJSONFile(filepath.Join(dir, "job.json"), &job); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := onlyJob(t); got.Label != "resumed" || len(got.Env) != 0 {
		t.Fatal("lost update or missed secret")
	}
}
