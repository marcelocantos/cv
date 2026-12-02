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
)

func TestNeedsHoldsWorkUntilCapacityReturns(t *testing.T) {
	var mu sync.Mutex
	freeBytes := int64(2 * 1024 * 1024 * 1024) // 2 GiB (short of 8 GiB)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/pressure" {
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		fb := freeBytes
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"level":"ok","cpu":{"percent":10},"memory":{"percent":80,"free_bytes":%d},"disk":{"free_bytes":100000000000}}`, fb)
	}))
	defer srv.Close()

	m := newMachine(t)
	dir := m.project(`
!heavy [needs: mem=8G]:
    touch SHARED/ran
`)
	logFile := m.shared("heavy.log")
	f, err := os.Create(logFile)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	cmd := m.cv(dir, "heavy")
	cmd.Env = append(cmd.Env, "CV_LOADMON_URL="+srv.URL)
	cmd.Stderr = f
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })

	waitFor(t, "heavy to wait for capacity", func() bool {
		data, _ := os.ReadFile(logFile)
		return strings.Contains(string(data), "is waiting for capacity")
	})
	if m.exists("ran") {
		t.Fatal("heavy ran while free memory was below 8G")
	}

	// Free up memory -> heavy must start and finish.
	mu.Lock()
	freeBytes = 16 * 1024 * 1024 * 1024
	mu.Unlock()

	if err := cmd.Wait(); err != nil {
		data, _ := os.ReadFile(logFile)
		t.Fatalf("cv heavy failed: %v\n%s", err, data)
	}
	if !m.exists("ran") {
		t.Fatal("heavy did not run after capacity returned")
	}
}

func TestNeedsAdmitsWorkAndWarnsOnceWhenLoadmonUnavailable(t *testing.T) {
	// Point CV_LOADMON_URL at a closed port.
	srv := httptest.NewServer(http.NotFoundHandler())
	deadURL := srv.URL
	srv.Close()

	m := newMachine(t)
	dir := m.project(`
!all: one two

!one [needs: mem=8G]:
    touch SHARED/one

!two [needs: mem=8G]:
    touch SHARED/two
`)
	cmd := m.cv(dir, "-j", "1", "all")
	cmd.Env = append(cmd.Env, "CV_LOADMON_URL="+deadURL)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("cv all failed without loadmon: %v\n%s", err, out)
	}
	if !m.exists("one") || !m.exists("two") {
		t.Fatal("rules did not run when loadmon was unavailable")
	}
	if n := strings.Count(string(out), "loadmon unavailable"); n != 1 {
		t.Fatalf("expected exactly 1 loadmon unavailable warning, got %d:\n%s", n, out)
	}
}

func TestInvalidNeedsAnnotationIsRejected(t *testing.T) {
	m := newMachine(t)
	dir := m.project("!bad [needs: ram=lots]:\n    true\n")
	out, err := m.cv(dir, "bad").CombinedOutput()
	if err == nil || !strings.Contains(string(out), "unknown resource") {
		t.Fatalf("want unknown resource error, got %v\n%s", err, out)
	}
}
