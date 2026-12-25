// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// endedJobWithT3Notice makes job 1: finished, its lease ended, and a T3
// notice registered for it through fakeT3.
func endedJobWithT3Notice(t *testing.T, fakeT3 string) *Ledger {
	t.Helper()
	state := t.TempDir()
	t.Setenv("CV_STATE_HOME", state)
	dir := filepath.Join(state, "jobs", "1")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeJSONFile(filepath.Join(dir, "job.json"), &Job{ID: "1", Args: []string{"build"}}); err != nil {
		t.Fatal(err)
	}
	if err := writeJSONFile(filepath.Join(dir, "result"), &jobResult{ExitCode: 0, Finished: time.Now()}); err != nil {
		t.Fatal(err)
	}
	l, err := OpenLedger("")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	lease, err := l.ClaimImmediate(&LeaseRequest{Pool: jobPool("1"), Owner: "test", JobID: "1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := l.End(lease); err != nil {
		t.Fatal(err)
	}
	if err := l.RegisterJobNotice("1", lease, &NotifySpec{Kind: NotifyT3, Target: "thread-1", CLIPath: fakeT3}); err != nil {
		t.Fatal(err)
	}
	return l
}

// fakeT3 writes a t3 client that records each message it is given, then
// sleeps for delay before exiting with status code.
func fakeT3(t *testing.T, delay time.Duration, code int) (path, record string) {
	t.Helper()
	dir := t.TempDir()
	path, record = filepath.Join(dir, "t3"), filepath.Join(dir, "sent")
	script := fmt.Sprintf("#!/bin/sh\necho sent >> %s\nsleep %g\nexit %d\n", record, delay.Seconds(), code)
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path, record
}

func sends(t *testing.T, record string) int {
	t.Helper()
	data, err := os.ReadFile(record)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(data), "sent\n")
}

func TestASlowT3SendIsNotSentAgain(t *testing.T) {
	path, record := fakeT3(t, 8*time.Second, 0)
	// Cut the send off once the fake t3 has recorded it, however long a
	// loaded machine takes to start it.
	old := notifyT3Context
	t.Cleanup(func() { notifyT3Context = old })
	notifyT3Context = func() (context.Context, context.CancelFunc) {
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			for ctx.Err() == nil {
				if data, _ := os.ReadFile(record); len(data) > 0 {
					cancel()
				}
				time.Sleep(20 * time.Millisecond)
			}
		}()
		return ctx, cancel
	}
	l := endedJobWithT3Notice(t, path)

	l.DeliverJobNotice("1")
	l.SweepJobNotices() // a second visitor finds nothing left to send

	if n := sends(t, record); n != 1 {
		t.Fatalf("the notice was handed to t3 %d times, want once", n)
	}
	var sentAt, lastErr string
	if err := l.db.QueryRow(`SELECT COALESCE(sent_at, ''), last_error FROM job_notify WHERE job_id = '1'`).Scan(&sentAt, &lastErr); err != nil {
		t.Fatal(err)
	}
	if sentAt == "" || !strings.Contains(lastErr, "may have been delivered") {
		t.Fatalf("sent_at=%q last_error=%q; want it recorded as sent, with the uncertainty noted", sentAt, lastErr)
	}
}

func TestAT3SendThatFailsIsRetried(t *testing.T) {
	path, record := fakeT3(t, 0, 1)
	l := endedJobWithT3Notice(t, path)
	l.DeliverJobNotice("1")
	if n := sends(t, record); n != notifyMaxAttempts {
		t.Fatalf("a failing t3 client was tried %d times, want %d", n, notifyMaxAttempts)
	}
}

func TestADeliveryClaimOutlastsTheSlowestDelivery(t *testing.T) {
	if notifyClaimTTL <= notifyWorstDelivery {
		t.Fatalf("a claim lasts %v but a delivery can take %v; another cv could send the notice again meanwhile",
			notifyClaimTTL, notifyWorstDelivery)
	}
}
