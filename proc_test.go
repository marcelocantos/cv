// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package cv

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestVerifiedKillKillsMatchingProcessGroup(t *testing.T) {
	token := newToken()
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "child.pid")
	script := "set -e\n# cv-lease=" + token + "\nsleep 60 &\necho $! > " + pidFile + "\nwait\nexit $?"
	cmd := exec.Command("sh", "-c", script)
	cmd.Env = append(os.Environ(), "CV_LEASE_TOKEN="+token)
	cmd.SysProcAttr = recipeProcAttr()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = cmd.Wait()
	})

	deadline := time.Now().Add(5 * time.Second)
	var childPID int
	for {
		if data, err := os.ReadFile(pidFile); err == nil {
			if n, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil && n > 1 {
				childPID = n
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for child pid")
		}
		time.Sleep(20 * time.Millisecond)
	}

	pgid := cmd.Process.Pid
	if !pgidHasToken(pgid, token) {
		t.Fatalf("pgidHasToken(%d, %q) = false, want true", pgid, token)
	}
	if err := killVerifiedProcessGroup(pgid, token, time.Second); err != nil {
		t.Fatalf("killVerifiedProcessGroup: %v", err)
	}
	_ = cmd.Wait()
	reapDeadline := time.Now().Add(2 * time.Second)
	for syscall.Kill(childPID, 0) == nil {
		if time.Now().After(reapDeadline) {
			t.Fatalf("child pid %d survived killVerifiedProcessGroup", childPID)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestVerifiedKillNeverKillsReusedPID(t *testing.T) {
	// Start an innocent process in its own process group with no matching
	// token, standing in for a PID/PGID reused by an unrelated process.
	innocent := exec.Command("sleep", "60")
	innocent.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := innocent.Start(); err != nil {
		t.Fatal(err)
	}
	// Reap in a goroutine so a killed child does not linger as a zombie
	// (kill(zombie, 0) would still succeed and mask a false kill).
	var waitErr error
	exited := make(chan struct{})
	go func() {
		waitErr = innocent.Wait()
		close(exited)
	}()
	defer func() {
		_ = syscall.Kill(-innocent.Process.Pid, syscall.SIGKILL)
		<-exited
	}()

	wrongToken := newToken()
	if pgidHasToken(innocent.Process.Pid, wrongToken) {
		t.Fatalf("pgidHasToken matched an innocent process with a different token")
	}
	if err := killVerifiedProcessGroup(innocent.Process.Pid, wrongToken, 500*time.Millisecond); err != nil {
		t.Fatalf("killVerifiedProcessGroup: %v", err)
	}
	// Give the kernel a moment in case a stray signal was sent.
	select {
	case <-exited:
		t.Fatalf("innocent process %d was killed despite token mismatch: %v", innocent.Process.Pid, waitErr)
	case <-time.After(150 * time.Millisecond):
	}
}

func TestVerifiedKillFindsGrandchildAfterLeaderExits(t *testing.T) {
	token := newToken()
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "grand.pid")
	// Start a background grandchild in the same PGID carrying the token in
	// its cmdline (so macOS SIP cannot hide envp on /bin/sh) and let the
	// group leader exit.
	grandScript := "# cv-lease=" + token + "\nsleep 60\nexit $?"
	cmd := exec.Command("sh", "-c", "sh -c \"$1\" </dev/null >/dev/null 2>&1 &\necho $! > "+pidFile, "sh", grandScript)
	cmd.Env = append(os.Environ(), "CV_LEASE_TOKEN="+token)
	cmd.SysProcAttr = recipeProcAttr()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pgid := cmd.Process.Pid
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}

	data, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	grandPID, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Kill(grandPID, syscall.SIGKILL) })

	if !pgidHasToken(pgid, token) {
		t.Fatalf("pgidHasToken(%d, %q) = false while grandchild %d is alive, want true", pgid, token, grandPID)
	}
	if err := killVerifiedProcessGroup(pgid, token, time.Second); err != nil {
		t.Fatalf("killVerifiedProcessGroup: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for syscall.Kill(grandPID, 0) == nil {
		if time.Now().After(deadline) {
			t.Fatalf("grandchild %d survived killVerifiedProcessGroup", grandPID)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestLosingLeaseStopsRecipeImmediately(t *testing.T) {
	clock := newFakeClock()
	l := testLedger(t, clock)
	token := newToken()
	id, err := l.ClaimImmediate(&LeaseRequest{Pool: "lab", Owner: "test", Token: token})
	if err != nil {
		t.Fatal(err)
	}
	lost := make(chan struct{})
	lease := &Lease{
		ledger: l,
		id:     id,
		lost:   lost,
		stop:   make(chan struct{}),
		kept:   make(chan struct{}),
	}
	close(lease.kept)

	var out, errBuf bytes.Buffer
	dir := t.TempDir()
	started := filepath.Join(dir, "started")
	done := make(chan error, 1)
	go func() {
		done <- runLeasedRecipe("touch "+started+"\nsleep 60", &out, &errBuf, os.Environ(), lease, nil, token)
	}()

	waitStart := time.Now().Add(5 * time.Second)
	for _, err := os.Stat(started); err != nil; _, err = os.Stat(started) {
		if time.Now().After(waitStart) {
			t.Fatal("timed out waiting for recipe to start")
		}
		time.Sleep(20 * time.Millisecond)
	}

	lostAt := time.Now()
	close(lost)

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("recipe returned nil after its lease was lost, want error")
		}
		if elapsed := time.Since(lostAt); elapsed > 15*time.Second {
			t.Fatalf("recipe took %v to stop after lease loss, want prompt termination", elapsed)
		}
	// Prompt means well inside a lease term (30 s); the slack is for a
	// heavily loaded machine, where this has taken 6 s.
	case <-time.After(15 * time.Second):
		t.Fatal("recipe kept running after its lease was lost")
	}
}
