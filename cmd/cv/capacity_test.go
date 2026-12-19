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
	freeBytes := int64(256 * 1024 * 1024) // 256 MiB (short of 1 GiB)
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
		fb := freeBytes
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"level":"ok","cpu":{"percent":10},"memory":{"percent":80,"free_bytes":%d},"disk":{"free_bytes":100000000000}}`, fb)
	}))
	defer srv.Close()

	m := newMachine(t)
	dir := m.project(`
!heavy [needs: mem=1G]:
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
		t.Fatal("heavy ran while free memory was below 1G")
	}

	// Free up memory -> heavy must start and finish.
	mu.Lock()
	freeBytes = 2 * 1024 * 1024 * 1024
	mu.Unlock()

	if err := cmd.Wait(); err != nil {
		data, _ := os.ReadFile(logFile)
		t.Fatalf("cv heavy failed: %v\n%s", err, data)
	}
	if !m.exists("ran") {
		t.Fatal("heavy did not run after capacity returned")
	}
}

func TestNeedsWaitsWhenLoadmonUnavailable(t *testing.T) {
	// Point CV_LOADMON_URL at a closed port. Fallback is delayed so the
	// job must wait for a reading rather than start.
	srv := httptest.NewServer(http.NotFoundHandler())
	deadURL := srv.URL
	srv.Close()

	m := newMachine(t)
	dir := m.project(`
!one [needs: cpu=1]:
    touch SHARED/one
`)
	logFile := m.shared("one.log")
	f, err := os.Create(logFile)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	cmd := m.cv(dir, "one")
	cmd.Env = append(cmd.Env,
		"CV_LOADMON_URL="+deadURL,
		"CV_CAPACITY_FALLBACK_AFTER=1h",
	)
	cmd.Stderr = f
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })

	waitFor(t, "one to wait for a capacity reading", func() bool {
		data, _ := os.ReadFile(logFile)
		return strings.Contains(string(data), "waiting for capacity reading")
	})
	if m.exists("one") {
		t.Fatal("rule ran while loadmon was unavailable")
	}
}

func TestNeedsFallbackHostLoadAdmitsWhenItFits(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	deadURL := srv.URL
	srv.Close()

	m := newMachine(t)
	dir := m.project(`
!one [needs: cpu=1]:
    touch SHARED/one
`)
	cmd := m.cv(dir, "one")
	cmd.Env = append(cmd.Env,
		"CV_LOADMON_URL="+deadURL,
		"CV_CAPACITY_FALLBACK_AFTER=0s",
		"CV_HOST_LOAD=0.5",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("cv one failed on host-load fallback: %v\n%s", err, out)
	}
	if !m.exists("one") {
		t.Fatal("rule did not run when host load fitted its cpu need")
	}
}

func TestNeedsFallbackHostLoadWaitsWhenCPUIsShort(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	deadURL := srv.URL
	srv.Close()

	m := newMachine(t)
	dir := m.project(`
!one [needs: cpu=1]:
    touch SHARED/one
`)
	logFile := m.shared("short.log")
	f, err := os.Create(logFile)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	cmd := m.cv(dir, "one")
	cmd.Env = append(cmd.Env,
		"CV_LOADMON_URL="+deadURL,
		"CV_CAPACITY_FALLBACK_AFTER=0s",
		"CV_HOST_LOAD=1000",
	)
	cmd.Stderr = f
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })

	waitFor(t, "one to wait because host load is short", func() bool {
		data, _ := os.ReadFile(logFile)
		return strings.Contains(string(data), "is waiting for capacity")
	})
	if m.exists("one") {
		t.Fatal("rule ran while host load left too few free cores")
	}
}

func TestStaleLoadmonReadingIsNotUsed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/pressure":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"level":"ok","cpu":{"percent":1},"memory":{"percent":10,"free_bytes":16000000000},"disk":{"free_bytes":100000000000}}`)
		case "/v1/health":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"sample_age_seconds":45}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	m := newMachine(t)
	dir := m.project(`
!one [needs: cpu=1]:
    touch SHARED/one
`)
	logFile := m.shared("stale.log")
	f, err := os.Create(logFile)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	cmd := m.cv(dir, "one")
	cmd.Env = append(cmd.Env,
		"CV_LOADMON_URL="+srv.URL,
		"CV_CAPACITY_FALLBACK_AFTER=1h",
	)
	cmd.Stderr = f
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })

	waitFor(t, "one to wait on a stale reading", func() bool {
		data, _ := os.ReadFile(logFile)
		return strings.Contains(string(data), "waiting for capacity reading")
	})
	if m.exists("one") {
		t.Fatal("rule ran on a stale loadmon reading")
	}
}

func TestStatusShowsWaitingForCapacityReading(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	deadURL := srv.URL
	srv.Close()

	m := newMachine(t)
	dir := m.project(`
!one [needs: cpu=1]:
    sleep 30
`)
	id := ""
	cmd := m.cv(dir, "-d", "one")
	cmd.Env = append(cmd.Env,
		"CV_LOADMON_URL="+deadURL,
		"CV_CAPACITY_FALLBACK_AFTER=1h",
	)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("cv -d: %v", err)
	}
	id = strings.TrimSpace(string(out))
	t.Cleanup(func() { m.cv(dir, "-cancel", id).Run() })

	waitFor(t, "status to say waiting for capacity reading", func() bool {
		st, _ := m.cv(dir, "-status", id).CombinedOutput()
		return strings.Contains(string(st), "waiting for capacity reading")
	})
}

func TestInvalidNeedsAnnotationIsRejected(t *testing.T) {
	m := newMachine(t)
	dir := m.project("!bad [needs: ram=lots]:\n    true\n")
	out, err := m.cv(dir, "bad").CombinedOutput()
	if err == nil || !strings.Contains(string(out), "unknown resource") {
		t.Fatalf("want unknown resource error, got %v\n%s", err, out)
	}
}

func TestImpossibleCPUNeedIsRejected(t *testing.T) {
	m := newMachine(t)
	dir := m.project("!bad [needs: cpu=999]:\n    true\n")
	out, err := m.cv(dir, "bad").CombinedOutput()
	if err == nil || !strings.Contains(string(out), "exceeds this machine") {
		t.Fatalf("want impossible cpu need rejected, got %v\n%s", err, out)
	}
}
