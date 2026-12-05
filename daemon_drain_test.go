// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A daemon told to stop while a start request is in flight finishes that
// request: the client gets its job back. Cutting the request off instead
// left the job claimed and never started, and the client's local retry
// found the submission taken (multi-process soak, 2026-12-05).
func TestAStoppingDaemonFinishesTheStartInFlight(t *testing.T) {
	state := t.TempDir()
	t.Setenv("CV_STATE_HOME", state)
	// A short socket path: macOS limits Unix socket paths to 104 bytes.
	sockDir, err := os.MkdirTemp("/tmp", "cvd-drain-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(sockDir) })
	sock := filepath.Join(sockDir, "s")
	t.Setenv("CV_DAEMON_SOCKET", sock)

	inFlight := make(chan struct{})
	proceed := make(chan struct{})
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	stopped := make(chan error, 1)
	go func() {
		stopped <- RunDaemon(ctx, &DaemonOptions{
			Exe: "/usr/bin/true",
			startHook: func() {
				close(inFlight)
				<-proceed
			},
		})
	}()
	deadline := time.Now().Add(10 * time.Second)
	for !daemonHealthy(sock) {
		if time.Now().After(deadline) {
			t.Fatal("the daemon did not come up")
		}
		time.Sleep(20 * time.Millisecond)
	}

	type reply struct {
		job *Job
		ok  bool
		err error
	}
	replies := make(chan reply, 1)
	go func() {
		job, ok, err := TryDaemonStartJob(&StartJobArgs{
			Dir:        t.TempDir(),
			Args:       []string{"build"},
			Submission: NewSubmissionKey(),
		})
		replies <- reply{job, ok, err}
	}()

	<-inFlight
	stop()
	// Let the daemon begin stopping while the request is held, then let
	// the request go on.
	time.Sleep(200 * time.Millisecond)
	close(proceed)

	got := <-replies
	if got.err != nil || !got.ok || got.job == nil {
		t.Fatalf("the start in flight when the daemon stopped got job=%v ok=%v err=%v; want its job", got.job, got.ok, got.err)
	}
	if err := <-stopped; err != nil {
		t.Fatalf("RunDaemon: %v", err)
	}
	if _, err := JobStatusOf(got.job.ID); err != nil {
		t.Fatalf("job %s: %v", got.job.ID, err)
	}
}
