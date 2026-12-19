// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"errors"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// A job's CPU counts work done by processes that have already ended: here
// a child spins for 0.6 s of CPU and exits while its parent sleeps.
func TestTreeCPUCountsChildrenThatHaveEnded(t *testing.T) {
	ended := filepath.Join(t.TempDir(), "ended")
	cmd := exec.Command("sh", "-c", `perl -e '1 while (times)[0] < 0.6'; touch "$0"; sleep 30`, ended)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cmd.Process.Kill(); cmd.Wait() }()
	if _, err := treeCPU(cmd.Process.Pid); errors.Is(err, errNoCPUReading) {
		t.Skip(err)
	}
	for deadline := time.Now().Add(30 * time.Second); !fileExists(ended); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the child did not finish its 0.6 s of work in 30 s")
		}
	}
	cpu, err := treeCPU(cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	if cpu < 550*time.Millisecond || cpu > 5*time.Second {
		t.Fatalf("tree CPU %s once the child had ended; want its 0.6 s", cpu)
	}
}

func TestCPUUtilisationReads(t *testing.T) {
	if _, _, err := cpuTicks(); errors.Is(err, errNoCPUReading) {
		t.Skip(err)
	}
	busy, err := cpuUtilisation()
	if err != nil || busy < 0 {
		t.Fatalf("cpu utilisation %v, %v", busy, err)
	}
}

func TestLoadAverageReads(t *testing.T) {
	la, err := loadAverage()
	if errors.Is(err, errNoCPUReading) {
		t.Skip(err)
	}
	if err != nil || la < 0 {
		t.Fatalf("load average %v, %v", la, err)
	}
}
