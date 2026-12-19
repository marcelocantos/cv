// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestPreemptKillYieldsPoolToHigherPriorityAndRequeues(t *testing.T) {
	m := newMachine(t)
	lowDir := m.project(`
!final [once] [pool: lab] [preempt: kill]: prereq
    echo low-start >> SHARED/events
    if [ ! -e SHARED/high-done ]; then
        sleep 30
    fi
    echo low-done >> SHARED/events

!prereq [once]:
    echo prereq >> SHARED/events
`)
	highDir := m.project(`
!urgent [pool: lab]:
    echo high-start >> SHARED/events
    sleep 0.2
    echo high-done >> SHARED/events
    touch SHARED/high-done
`)

	lowCmd := m.cv(lowDir, "final")
	if err := lowCmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lowCmd.Process.Kill() })
	waitFor(t, "low-priority preemptible rule to start", func() bool {
		return m.exists("events") && strings.Contains(strings.Join(m.lines("events"), " "), "low-start")
	})

	// High-priority arrival must preempt low, run to completion, and let low
	// re-queue and finish only the preempted node (not prereq).
	if out, err := m.cv(highDir, "-priority", "10", "urgent").CombinedOutput(); err != nil {
		t.Fatalf("urgent failed: %v\n%s", err, out)
	}
	if err := lowCmd.Wait(); err != nil {
		t.Fatalf("preempted low job failed instead of re-queuing cleanly: %v", err)
	}

	got := m.lines("events")
	want := []string{"prereq", "low-start", "high-start", "high-done", "low-start", "low-done"}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("event sequence = %v, want %v", got, want)
	}
}

func TestPreemptNeverIsNotPreempted(t *testing.T) {
	m := newMachine(t)
	lowDir := m.project(`
!hold [pool: lab]:
    echo low-start >> SHARED/events
    touch SHARED/holding
    while [ ! -e SHARED/go ]; do sleep 0.05; done
    echo low-done >> SHARED/events
`)
	highDir := m.project(`
!urgent [pool: lab]:
    echo high-ran >> SHARED/events
`)

	lowCmd := m.cv(lowDir, "hold")
	if err := lowCmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lowCmd.Process.Kill() })
	waitFor(t, "low to hold lab", func() bool { return m.exists("holding") })

	highCmd := m.startQueued(highDir, "-priority", "10", "urgent")
	// Give plenty of time past preemptCheckInterval: default [preempt: never]
	// must NOT be preempted.
	time.Sleep(1200 * time.Millisecond)
	if strings.Contains(strings.Join(m.lines("events"), " "), "high-ran") {
		t.Fatal("default [preempt: never] holder was preempted")
	}

	m.touch("go")
	if err := lowCmd.Wait(); err != nil {
		t.Fatalf("low failed: %v", err)
	}
	if err := highCmd.Wait(); err != nil {
		t.Fatalf("high failed: %v", err)
	}
	if got := strings.Join(m.lines("events"), " "); got != "low-start low-done high-ran" {
		t.Fatalf("events = %q, want %q", got, "low-start low-done high-ran")
	}
}

func TestPreemptPauseStopsAndResumesRecipeWhenCPUShort(t *testing.T) {
	var mu sync.Mutex
	cpuPercent := 10.0 // plenty of free CPU at start
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/health" {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"state":"ok","sample_age_seconds":0.5}`)
			return
		}
		if r.URL.Path != "/v1/pressure" {
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		cp := cpuPercent
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"level":"ok","cpu":{"percent":%.1f},"memory":{"percent":20,"free_bytes":16000000000},"disk":{"free_bytes":100000000000}}`, cp)
	}))
	defer srv.Close()

	m := newMachine(t)
	lowDir := m.project(`
!bg [needs: cpu=10%] [preempt: pause]:
    touch SHARED/bg-started
    while [ ! -e SHARED/stop-bg ]; do
        echo tick >> SHARED/ticks
        sleep 0.1
    done
    touch SHARED/bg-done
`)
	highDir := m.project(`
!urgent [needs: cpu=20%]:
    touch SHARED/high-ran
`)

	lowCmd := m.cv(lowDir, "bg")
	lowCmd.Env = append(lowCmd.Env, "CV_LOADMON_URL="+srv.URL)
	if err := lowCmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lowCmd.Process.Kill() })
	waitFor(t, "bg to start ticking", func() bool {
		return m.exists("ticks") && len(m.lines("ticks")) >= 2
	})

	// Simulate CPU shortage and queue a high-priority CPU waiter.
	mu.Lock()
	cpuPercent = 99.0
	mu.Unlock()

	highLog := m.shared("high.log")
	f, err := os.Create(highLog)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	highCmd := m.cv(highDir, "-priority", "10", "urgent")
	highCmd.Env = append(highCmd.Env, "CV_LOADMON_URL="+srv.URL)
	highCmd.Stderr = f
	if err := highCmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = highCmd.Process.Kill() })

	waitFor(t, "high-priority CPU waiter to queue", func() bool {
		data, _ := os.ReadFile(highLog)
		return strings.Contains(string(data), "is waiting for capacity")
	})

	// Wait until bg actually stops ticking (SIGSTOPped by its lease watcher).
	waitFor(t, "bg recipe to pause under CPU pressure", func() bool {
		before := len(m.lines("ticks"))
		time.Sleep(350 * time.Millisecond)
		return len(m.lines("ticks")) == before
	})

	// CPU frees up -> high runs and finishes -> bg resumes (SIGCONT) and finishes.
	mu.Lock()
	cpuPercent = 10.0
	mu.Unlock()

	if err := highCmd.Wait(); err != nil {
		t.Fatalf("high failed: %v", err)
	}
	if !m.exists("high-ran") {
		t.Fatal("high did not run after CPU freed up")
	}

	// Confirm bg resumed ticking after high finished.
	before := len(m.lines("ticks"))
	waitFor(t, "bg to resume ticking after high finishes", func() bool {
		return len(m.lines("ticks")) > before
	})

	m.touch("stop-bg")
	if err := lowCmd.Wait(); err != nil {
		t.Fatalf("bg failed after resuming: %v", err)
	}
	if !m.exists("bg-done") {
		t.Fatal("bg did not complete after resuming")
	}
}

func TestInvalidPreemptAnnotationIsRejected(t *testing.T) {
	m := newMachine(t)
	dir := m.project("!bad [preempt: maybe]:\n    true\n")
	out, err := m.cv(dir, "bad").CombinedOutput()
	if err == nil || !strings.Contains(string(out), "invalid [preempt: maybe]") {
		t.Fatalf("want invalid [preempt:] error, got %v\n%s", err, out)
	}
}
