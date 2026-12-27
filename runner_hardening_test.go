// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"bytes"
	"context"

	"os"
	"path/filepath"
	"time"

	"strings"
	"testing"
)

func TestColdRunnerRetry(t *testing.T) {
	slot := t.TempDir()
	submission := strings.Repeat("a", 64)
	legacy := filepath.Join(slot, "cold-"+submission, "tree")
	if err := os.MkdirAll(legacy, 0700); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{legacy: true}
	for range 2 {
		tree, err := newColdRunnerTree(slot, submission)
		if err != nil || seen[tree] {
			t.Fatalf("retry did not get a fresh tree: %q, %v", tree, err)
		}
		if _, err := OpenWorkspace(tree, filepath.Join(filepath.Dir(tree), "tree.json")); err != nil {
			t.Fatal(err)
		}
		seen[tree] = true
	}
	for tree := range seen {
		if _, err := os.Stat(tree); err != nil {
			t.Fatal(err)
		}
		if !isColdRunnerTree(tree, slot, submission) ||
			isColdRunnerTree(tree, slot, strings.Repeat("b", 64)) ||
			isColdRunnerTree(tree, filepath.Dir(slot), submission) ||
			isColdRunnerTree(filepath.Join(tree, "tree"), slot, submission) {
			t.Fatalf("wrong workspace ownership for %q", tree)
		}
	}
}

func TestRunnerReplyIsValidated(t *testing.T) {
	for _, tc := range []struct {
		name   string
		reply  runnerReply
		reject bool
		exit   int
	}{
		{name: "unknown state", reply: runnerReply{State: "running\n::step forged"}, reject: true},
		{name: "oversized log", reply: runnerReply{State: JobRunning, Log: make([]byte, runnerLogChunk+1)}, reject: true},
		{name: "overflowed exit", reply: runnerReply{State: JobFailed, Exit: 256}, exit: 1},
		{name: "negative exit", reply: runnerReply{State: JobFailed, Exit: -2}, exit: 1},
		{name: "negative sync bytes", reply: runnerReply{State: JobRunning, SyncBytes: -1}, reject: true},
		{name: "negative sync seconds", reply: runnerReply{State: JobRunning, SyncSeconds: -1}, reject: true},
		{name: "valid failed exit", reply: runnerReply{State: JobFailed, Exit: 255}, exit: 255},
		{name: "full log chunk", reply: runnerReply{State: JobRunning, Log: make([]byte, runnerLogChunk)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var frame bytes.Buffer
			if err := sendRunnerFrame(&frame, tc.reply); err != nil {
				t.Fatal(err)
			}
			var got runnerReply
			err := readRunnerFrame(&frame, &got)
			if (err != nil) != tc.reject || err == nil && got.Exit != tc.exit {
				t.Errorf("decoded exit %d, error %v; want exit %d, rejected %t", got.Exit, err, tc.exit, tc.reject)
			}
		})
	}
}

func TestStoredRunnerStateIsDisplayData(t *testing.T) {
	dir := t.TempDir()
	if err := writeJSONFile(dir+"/"+runnerLegFile, &runnerRecord{RunnerLeg: RunnerLeg{State: "running\x1b[2J\nforged"}}); err != nil {
		t.Fatal(err)
	}
	leg := readRunnerLeg(dir)
	if leg == nil || strings.ContainsAny(leg.State, "\x1b\n") || !strings.Contains(leg.State, `\x1b`) {
		t.Fatalf("display state = %+v", leg)
	}
}

func TestRunnerReclaimsExpiredWorkspace(t *testing.T) {
	root := t.TempDir()
	t.Setenv("CV_STATE_HOME", filepath.Join(root, "state"))
	project, oldSubmission := hashString("project"), hashString("old-leg")
	slot := filepath.Join(root, "workspaces", project)
	tree := filepath.Join(slot, "tree")
	if err := os.MkdirAll(tree, 0o700); err != nil {
		t.Fatal(err)
	}
	job, err := detachedTestJob(t, &StartJobArgs{Exe: buildCV(t), Dir: tree, Args: []string{"--", "/bin/sleep", "60"}, Env: os.Environ(), Submission: oldSubmission})
	if err != nil {
		t.Fatal(err)
	}

	dir, err := jobDir(job.ID)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithDeadline(context.Background(), time.Now())
	defer cancel()
	if err := requestRunnerCancel(ctx, job.ID, dir); err == nil || !strings.Contains(err.Error(), "is still pending") {
		t.Fatalf("unconfirmed cancellation = %v", err)
	}
	ledger, err := OpenLedger("")
	if err != nil {
		t.Fatal(err)
	}
	defer ledger.Close()
	active := filepath.Join(slot, "active.json")
	if err := writeJSONFile(active, oldSubmission); err != nil {
		t.Fatal(err)
	}
	req := &runnerRequest{Version: runnerProtocol, Submission: hashString("later-leg"), Project: project, Action: "status"}
	reply, err := handleRunnerRequest(root, ledger, req, nil, nil)
	if err != nil || !reply.Busy {
		t.Fatalf("fresh coordinator: reply %+v, error %v", reply, err)
	}
	old := time.Now().Add(-2 * runnerWait)
	if err := os.Chtimes(active, old, old); err != nil {
		t.Fatal(err)
	}
	shorten(t, &runnerReclaimGrace, time.Nanosecond)
	reply, err = handleRunnerRequest(root, ledger, req, nil, nil)
	if err != nil || !reply.Busy || reply.Reclaimed {
		t.Fatalf("a first stale look should not reclaim: reply %+v, error %v", reply, err)
	}
	time.Sleep(time.Millisecond)
	reply, err = handleRunnerRequest(root, ledger, req, nil, nil)
	if err != nil || reply.Busy || !reply.Reclaimed {
		t.Fatalf("expired coordinator: reply %+v, error %v", reply, err)
	}
	status, err := JobStatusOf(job.ID)
	if err != nil || status.State != JobCancelled {
		t.Fatalf("orphan status %+v, error %v", status, err)
	}
}

func TestPruneRunnerSyncRecords(t *testing.T) {
	slot := t.TempDir()
	now := time.Now()
	expired, active, current, fresh := hashString("expired"), hashString("active"), hashString("current"), hashString("fresh")
	preserved := []string{active, current, fresh, "tree", "active"}
	for _, key := range append(preserved, expired) {
		file := filepath.Join(slot, key+".json")
		if err := writeJSONFile(file, runnerSyncRecord{}); err != nil {
			t.Fatal(err)
		}
		if key != fresh {
			then := now.Add(-2 * runnerSyncRetention)
			if err := os.Chtimes(file, then, then); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := pruneRunnerRecords(slot, active, current, now); err != nil {
		t.Fatal(err)
	}
	if fileExists(filepath.Join(slot, expired+".json")) {
		t.Fatal("expired record survived")
	}
	for _, key := range preserved {
		if !fileExists(filepath.Join(slot, key+".json")) {
			t.Errorf("removed %q", key)
		}
	}
}
