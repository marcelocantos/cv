// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package cv

import (
	"os"
	"os/exec"
	"strconv"
	"testing"
	"time"
)

// A recipe that exits on SIGTERM frees its process group id, and another
// process can take that id between two looks at the group. This makes it
// happen: Linux lets a privileged process choose the next pid. Elsewhere
// TestAVerifiedGroupIsCheckedAgainBeforeEverySignal stands in for it. It
// runs as root in a privileged container, and skips elsewhere.
func TestVerifiedKillSparesAGroupThatReusesTheID(t *testing.T) {
	const lastPID = "/proc/sys/kernel/ns_last_pid"
	if data, err := os.ReadFile(lastPID); err != nil || os.WriteFile(lastPID, data, 0) != nil {
		t.Skip("this process may not choose the next pid")
	}
	token := newToken()
	recipe := exec.Command("sh", "-c", "# cv-lease="+token+"\nsleep 60\nexit $?")
	recipe.SysProcAttr = recipeProcAttr()
	if err := recipe.Start(); err != nil {
		t.Fatal(err)
	}
	pgid := recipe.Process.Pid
	// Linux counts start times in ticks, and no pid comes round again
	// within one unless a test asks for it. Nor does a process show its
	// command line, and so the token, at the very moment it starts.
	forked := startClock()
	for deadline := time.Now().Add(testWaitLimit); !pgidHasToken(pgid, token) || startClock() < forked+2*startTick; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for the recipe to start")
		}
	}

	killed := make(chan error, 1)
	go func() { killed <- killVerifiedProcessGroup(pgid, token, time.Second) }()
	_ = recipe.Wait() // the SIGTERM ends it, and this frees its pid

	// Go's own threads take pids too, so it may need a few tries.
	var stranger *exec.Cmd
	for try := 0; stranger == nil; try++ {
		if try == 100 {
			t.Skipf("no process got pid %d", pgid)
		}
		if err := os.WriteFile(lastPID, []byte(strconv.Itoa(pgid-1)), 0); err != nil {
			t.Fatal(err)
		}
		c := exec.Command("sleep", "60")
		c.SysProcAttr = recipeProcAttr()
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		if c.Process.Pid == pgid {
			stranger = c
			continue
		}
		_ = c.Process.Kill()
		_ = c.Wait()
	}
	exited := make(chan struct{})
	go func() { _ = stranger.Wait(); close(exited) }()

	if err := <-killed; err != nil {
		t.Fatalf("killVerifiedProcessGroup: %v", err)
	}
	select {
	case <-exited:
		t.Fatalf("the unrelated process that took pid %d was killed", pgid)
	case <-time.After(200 * time.Millisecond):
	}
	_ = stranger.Process.Kill()
	<-exited
}
