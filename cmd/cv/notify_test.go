// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"

	_ "github.com/mattn/go-sqlite3"
)

type receivedWebhook struct {
	Path           string
	Auth           string
	IdempotencyKey string
	Payload        struct {
		Event    string   `json:"event"`
		JobID    string   `json:"job_id"`
		State    string   `json:"state"`
		ExitCode int      `json:"exit_code"`
		Dir      string   `json:"dir"`
		Args     []string `json:"args"`
		Attempts int      `json:"attempts"`
		LogPath  string   `json:"log_path"`
	}
}

func TestWebhookDeliveredOnJobDoneAndSecretsScrubbed(t *testing.T) {
	const (
		secretPath  = "/hook/unguessable-9f8e7d6c"
		secretToken = "single-use-secret-token-xyz"
	)
	var mu sync.Mutex
	var got []receivedWebhook
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var rec receivedWebhook
		rec.Path = r.URL.Path
		rec.Auth = r.Header.Get("Authorization")
		rec.IdempotencyKey = r.Header.Get("Idempotency-Key")
		_ = json.Unmarshal(body, &rec.Payload)
		mu.Lock()
		got = append(got, rec)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	dir := project(t, `
!ok:
    echo "url=$CV_WEBHOOK_URL tok=$CV_WEBHOOK_TOKEN" > envcheck.txt
    echo ran-ok
`)
	cmd := runCV(dir, "-d", "ok")
	cmd.Env = append(cmd.Env,
		"CV_WEBHOOK_URL="+srv.URL+secretPath,
		"CV_WEBHOOK_TOKEN="+secretToken,
	)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("cv -d: %v", err)
	}
	id := strings.TrimSpace(string(out))
	if code := waitJob(t, dir, id); code != 0 {
		t.Fatalf("cv -wait exited %d\n%s", code, jobLog(t, dir, id))
	}

	waitFor(t, "webhook delivery", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(got) >= 1
	})

	mu.Lock()
	if len(got) != 1 {
		mu.Unlock()
		t.Fatalf("got %d webhooks, want 1", len(got))
	}
	w := got[0]
	mu.Unlock()
	if w.Path != secretPath {
		t.Errorf("webhook path = %q, want %q", w.Path, secretPath)
	}
	if w.Auth != "Bearer "+secretToken {
		t.Errorf("Authorization = %q, want Bearer token", w.Auth)
	}
	if w.IdempotencyKey == "" {
		t.Errorf("missing Idempotency-Key header")
	}
	if w.Payload.Event != "job.ended" || w.Payload.JobID != id || w.Payload.State != "done" || w.Payload.ExitCode != 0 {
		t.Errorf("unexpected payload: %+v", w.Payload)
	}
	if w.Payload.LogPath == "" {
		t.Errorf("payload missing log_path")
	}

	// Recipes must never inherit webhook secrets.
	envCheck, err := os.ReadFile(filepath.Join(dir, "envcheck.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(envCheck)) != "url= tok=" {
		t.Errorf("recipe saw webhook secrets in env: %q", string(envCheck))
	}

	// Single-use token and secret path must be scrubbed from the ledger after delivery.
	db, err := sql.Open("sqlite3", filepath.Join(dir, ".registry", "ledger.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	waitFor(t, "ledger notice marked sent", func() bool {
		var sentAt sql.NullString
		_ = db.QueryRow(`SELECT sent_at FROM job_notify WHERE job_id = ?`, id).Scan(&sentAt)
		return sentAt.Valid
	})
	var storedTarget, storedToken string
	if err := db.QueryRow(`SELECT target, token FROM job_notify WHERE job_id = ?`, id).Scan(&storedTarget, &storedToken); err != nil {
		t.Fatal(err)
	}
	if storedToken != "" {
		t.Errorf("single-use token was not scrubbed after delivery: %q", storedToken)
	}
	if strings.Contains(storedTarget, "unguessable") {
		t.Errorf("secret webhook URL path was not redacted after delivery: %q", storedTarget)
	}
}

func TestWebhookDeliveredOnJobFailedAndCancelled(t *testing.T) {
	var mu sync.Mutex
	var got []receivedWebhook
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var rec receivedWebhook
		_ = json.Unmarshal(body, &rec.Payload)
		mu.Lock()
		got = append(got, rec)
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	dir := project(t, `
!bad:
    exit 3

!slow:
    touch started
    sleep 60
`)
	// Failed job via -webhook flag.
	out, err := runCV(dir, "-d", "-webhook", srv.URL+"/fail", "bad").Output()
	if err != nil {
		t.Fatalf("cv -d bad: %v", err)
	}
	badID := strings.TrimSpace(string(out))
	if code := waitJob(t, dir, badID); code != 1 {
		t.Fatalf("cv -wait bad exited %d, want 1", code)
	}

	// Cancelled job via -webhook flag.
	out, err = runCV(dir, "-d", "-webhook", srv.URL+"/cancel", "slow").Output()
	if err != nil {
		t.Fatalf("cv -d slow: %v", err)
	}
	slowID := strings.TrimSpace(string(out))
	waitFor(t, "slow to start", func() bool {
		_, err := os.Stat(filepath.Join(dir, "started"))
		return err == nil
	})
	if out, err := runCV(dir, "-cancel", slowID).CombinedOutput(); err != nil {
		t.Fatalf("cv -cancel: %v\n%s", err, out)
	}

	waitFor(t, "both webhooks to arrive", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(got) >= 2
	})

	mu.Lock()
	defer mu.Unlock()
	if len(got) != 2 {
		t.Fatalf("got %d webhooks, want 2: %+v", len(got), got)
	}
	byID := map[string]receivedWebhook{}
	for _, r := range got {
		byID[r.Payload.JobID] = r
	}
	if r := byID[badID]; r.Payload.State != "failed" || r.Payload.ExitCode != 1 {
		t.Errorf("failed webhook = %+v", r.Payload)
	}
	if r := byID[slowID]; r.Payload.State != "cancelled" {
		t.Errorf("cancelled webhook = %+v", r.Payload)
	}
}

func TestWebhookDeliveredOnceWhenSupervisorIsKilled(t *testing.T) {
	if testing.Short() {
		t.Skip("waits for a lease to run out")
	}
	t.Parallel()
	var mu sync.Mutex
	var got []receivedWebhook
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var rec receivedWebhook
		_ = json.Unmarshal(body, &rec.Payload)
		mu.Lock()
		got = append(got, rec)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	dir := project(t, `
!slow:
    touch started
    sleep 60
`)
	out, err := runCV(dir, "-d", "-webhook", srv.URL+"/lapsed", "slow").Output()
	if err != nil {
		t.Fatalf("cv -d: %v", err)
	}
	id := strings.TrimSpace(string(out))
	waitFor(t, "slow to start", func() bool {
		_, err := os.Stat(filepath.Join(dir, "started"))
		return err == nil
	})

	// Kill the supervisor without letting it clean up.
	syscall.Kill(-jobPID(t, dir, id), syscall.SIGKILL)
	waitForWithin(t, leaseTerm+leaseTermSlack, "job to lapse and report interrupted", func() bool {
		return jobState(t, dir, id) == "interrupted"
	})
	// Visiting status again must not send a duplicate notice.
	_ = jobState(t, dir, id)

	mu.Lock()
	defer mu.Unlock()
	if len(got) != 1 {
		t.Fatalf("got %d webhooks for supervisor-killed job, want exactly 1", len(got))
	}
	if got[0].Payload.JobID != id || got[0].Payload.State != "interrupted" {
		t.Errorf("unexpected payload: %+v", got[0].Payload)
	}
}

func TestWebhookRetriesTransientFailureAndNeverFailsJob(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		if n <= 2 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	dir := project(t, "!ok:\n    true\n")
	out, err := runCV(dir, "-d", "-webhook", srv.URL+"/retry", "ok").Output()
	if err != nil {
		t.Fatalf("cv -d: %v", err)
	}
	id := strings.TrimSpace(string(out))
	if code := waitJob(t, dir, id); code != 0 {
		t.Fatalf("cv -wait exited %d, want 0", code)
	}
	waitFor(t, "webhook retries to succeed", func() bool {
		return hits.Load() >= 3
	})
	if got := hits.Load(); got != 3 {
		t.Fatalf("webhook received %d attempts, want 3 (2 x 503 + 1 x 200)", got)
	}
}

func TestWebhookPermanent401StopsImmediately(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	dir := project(t, "!ok:\n    true\n")
	cmd := runCV(dir, "-d", "-webhook", srv.URL+"/once", "ok")
	cmd.Env = append(cmd.Env, "CV_WEBHOOK_TOKEN=already-spent")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("cv -d: %v", err)
	}
	id := strings.TrimSpace(string(out))
	if code := waitJob(t, dir, id); code != 0 {
		t.Fatalf("cv -wait exited %d, want 0 even when webhook rejects token", code)
	}
	db, err := sql.Open("sqlite3", filepath.Join(dir, ".registry", "ledger.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	waitFor(t, "permanent 401 recorded in ledger", func() bool {
		var sentAt sql.NullString
		_ = db.QueryRow(`SELECT sent_at FROM job_notify WHERE job_id = ?`, id).Scan(&sentAt)
		return sentAt.Valid
	})
	if got := hits.Load(); got != 1 {
		t.Fatalf("webhook received %d attempts after 401, want 1", got)
	}
}

func TestT3AutoNotifyOnJobEnd(t *testing.T) {
	binDir := t.TempDir()
	logFile := filepath.Join(binDir, "t3.calls")
	fakeT3 := filepath.Join(binDir, "t3")
	script := "#!/bin/sh\necho \"$@\" >> " + logFile + "\n"
	if err := os.WriteFile(fakeT3, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	dir := project(t, "!ok:\n    echo hi\n")
	cmd := runCV(dir, "-d", "ok")
	cmd.Env = append(cmd.Env,
		"T3CODE_THREAD_ID=thread-test-123",
		"T3CODE_CLI_PATH="+fakeT3,
	)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("cv -d: %v", err)
	}
	id := strings.TrimSpace(string(out))
	if code := waitJob(t, dir, id); code != 0 {
		t.Fatalf("cv -wait exited %d", code)
	}

	waitFor(t, "fake t3 invocation", func() bool {
		data, err := os.ReadFile(logFile)
		return err == nil && len(data) > 0
	})
	data, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("fake t3 was not invoked: %v", err)
	}
	got := string(data)
	if !strings.Contains(got, "thread send thread-test-123") || !strings.Contains(got, "cv job "+id+" done") || !strings.Contains(got, "cv -log "+id) {
		t.Fatalf("unexpected fake t3 invocation: %q", got)
	}
}

func TestInvalidWebhookURLIsRejectedBeforeDetach(t *testing.T) {
	dir := project(t, "!ok:\n    true\n")
	out, err := runCV(dir, "-d", "-webhook", "ftp://not-http", "ok").CombinedOutput()
	if err == nil || !strings.Contains(string(out), "invalid webhook URL") {
		t.Fatalf("want invalid webhook URL error, got %v\n%s", err, out)
	}
	if entries, _ := os.ReadDir(filepath.Join(dir, ".registry", "jobs")); len(entries) != 0 {
		t.Fatalf("a job was registered although the webhook URL was invalid")
	}
}
