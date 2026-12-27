// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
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
	wait := runCV(dir, "-wait", id)
	wait.Env = append(wait.Env, "T3CODE_THREAD_ID=thread-A")
	if err := wait.Run(); err != nil {
		t.Fatalf("cv -wait: %v\n%s", err, jobLog(t, dir, id))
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
	waitForWithin(t, leaseTerm+testWaitLimit, "job to lapse and report interrupted", func() bool {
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

// fakeT3Logger writes a t3 client that appends its arguments to a log.
func fakeT3Logger(t *testing.T) (path, log string) {
	t.Helper()
	binDir := t.TempDir()
	path, log = filepath.Join(binDir, "t3"), filepath.Join(binDir, "t3.calls")
	if err := os.WriteFile(path, []byte("#!/bin/sh\necho \"$@\" >> "+log+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return path, log
}

// collectedBy reads who collected job id's notice from the ledger.
func collectedBy(t *testing.T, dir, id string) sql.NullInt64 {
	t.Helper()
	db, err := sql.Open("sqlite3", filepath.Join(dir, ".registry", "ledger.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var by sql.NullInt64
	if err := db.QueryRow(`SELECT collected_by FROM job_notify WHERE job_id = ?`, id).Scan(&by); err != nil {
		t.Fatal(err)
	}
	return by
}

// jobArgs reads the arguments job id runs, from cv -status -json.
func jobArgs(t *testing.T, dir, id string) []string {
	t.Helper()
	out, err := runCV(dir, "-status", "-json", id).Output()
	if err != nil {
		t.Fatalf("cv -status -json %s: %v", id, err)
	}
	var jobs []struct {
		ID   string   `json:"id"`
		Args []string `json:"args"`
	}
	if err := json.Unmarshal(out, &jobs); err != nil {
		t.Fatalf("cv -status -json: %v\n%s", err, out)
	}
	for _, j := range jobs {
		if j.ID == id {
			return j.Args
		}
	}
	t.Fatalf("job %s not in cv -status -json", id)
	return nil
}

// 🎯T21: cv -d -wait starts a detached job, waits for it, and exits with
// its status. The cv that waited reported the end, so no notice is sent.
func TestADetachedJobStartedWithWaitIsNotNotified(t *testing.T) {
	fakeT3, calls := fakeT3Logger(t)
	dir := project(t, "!slow:\n    sleep 1\n")
	thread := []string{"T3CODE_THREAD_ID=thread-A", "T3CODE_CLI_PATH=" + fakeT3}

	start := runCV(dir, "-d", "-wait", "-label", "slow job", "slow")
	start.Env = append(start.Env, thread...)
	out, err := start.Output()
	if err != nil {
		t.Fatalf("cv -d -wait slow: %v", err)
	}
	id := strings.TrimSpace(string(out))
	if by := collectedBy(t, dir, id); !by.Valid {
		t.Fatal("the notice was not recorded as collected by the cv that waited")
	}
	for _, a := range jobArgs(t, dir, id) {
		if strings.Contains(a, "wait") || a == "-d" {
			t.Fatalf("job %s runs %q, which carries the start-only flag %q", id, jobArgs(t, dir, id), a)
		}
	}
	// A later wait finds nothing left to send.
	if code := waitJob(t, dir, id); code != 0 {
		t.Fatalf("cv -wait exited %d", code)
	}

	// A failing job: the exit status is the job's own.
	broken := runCV(dir, "-d", "-wait", "--", "sh", "-c", "exit 3")
	broken.Env = append(broken.Env, thread...)
	_ = broken.Run()
	if code := broken.ProcessState.ExitCode(); code != 3 {
		t.Fatalf("cv -d -wait -- sh -c 'exit 3' exited %d, want the job's 3", code)
	}

	// An ad-hoc command after --.
	adhoc := runCV(dir, "-d", "-wait", "--", "true")
	adhoc.Env = append(adhoc.Env, thread...)
	if err := adhoc.Run(); err != nil {
		t.Fatalf("cv -d -wait -- true: %v", err)
	}

	if data, err := os.ReadFile(calls); err == nil {
		t.Fatalf("t3 was sent a notice for a job its starter waited for: %q", data)
	}
}

// If the cv waiting in cv -d -wait is stopped (by `timeout`, say), the job
// carries on and notifies when it ends.
func TestADetachedWaitThatIsStoppedFallsBackToANotice(t *testing.T) {
	fakeT3, calls := fakeT3Logger(t)
	dir := project(t, "!slow:\n    sleep 3\n")

	start := runCV(dir, "-d", "-wait", "slow")
	start.Env = append(start.Env, "T3CODE_THREAD_ID=thread-A", "T3CODE_CLI_PATH="+fakeT3)
	stdout, err := start.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := start.Start(); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		t.Fatalf("reading the job id: %v", err)
	}
	id := strings.TrimSpace(line)
	if err := start.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	_ = start.Wait()
	if code := start.ProcessState.ExitCode(); code != 128+int(syscall.SIGTERM) {
		t.Fatalf("signalled cv -d -wait exited %d, want %d", code, 128+int(syscall.SIGTERM))
	}

	// The job was detached: it ends on its own, and notifies.
	if code := waitJob(t, dir, id); code != 0 {
		t.Fatalf("job %s: cv -wait exited %d", id, code)
	}
	waitFor(t, "the notice", func() bool {
		data, err := os.ReadFile(calls)
		return err == nil && strings.Contains(string(data), "thread send thread-A") && strings.Contains(string(data), "cv job "+id+" done")
	})
	if by := collectedBy(t, dir, id); by.Valid {
		t.Fatalf("a sent notice is recorded as collected by %d", by.Int64)
	}
}

// Another thread cannot take the original thread's notice.
func TestAnotherThreadsWaitLeavesTheNoticeAlone(t *testing.T) {
	fakeT3, calls := fakeT3Logger(t)
	dir := project(t, "!slow:\n    sleep 1\n")
	thread := []string{"T3CODE_THREAD_ID=thread-A", "T3CODE_CLI_PATH=" + fakeT3}

	start := runCV(dir, "-d", "slow")
	start.Env = append(start.Env, thread...)
	out, err := start.Output()
	if err != nil {
		t.Fatalf("cv -d: %v", err)
	}
	id := strings.TrimSpace(string(out))

	wait := runCV(dir, "-wait="+id)
	wait.Env = append(wait.Env, "T3CODE_THREAD_ID=thread-B", "T3CODE_CLI_PATH="+fakeT3)
	if err := wait.Run(); err != nil {
		t.Fatalf("cv -wait=%s: %v", id, err)
	}
	waitFor(t, "the notice to thread-A", func() bool {
		data, err := os.ReadFile(calls)
		return err == nil && strings.Contains(string(data), "thread send thread-A") && strings.Contains(string(data), "cv job "+id+" done")
	})
	if by := collectedBy(t, dir, id); by.Valid {
		t.Fatalf("cv -wait collected the notice (%d)", by.Int64)
	}
}

// A coordinator hears of a failure at once, though another thread waited,
// and not of a success that thread was told of.
func TestAnotherThreadsWaitSettlesOnlyACoordinatorsSuccess(t *testing.T) {
	for _, exit := range []int{0, 3} {
		t.Run(fmt.Sprintf("exit %d", exit), func(t *testing.T) {
			fakeT3, calls := fakeT3Logger(t)
			config := t.TempDir()
			if err := os.WriteFile(filepath.Join(config, "coordinators"), []byte("thread-A\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			dir := project(t, fmt.Sprintf("!slow:\n    sleep 2; exit %d\n", exit))
			start := runCV(dir, "-d", "slow")
			start.Env = append(start.Env, "CV_CONFIG_HOME="+config, "T3CODE_THREAD_ID=thread-A", "T3CODE_CLI_PATH="+fakeT3)
			out, err := start.Output()
			if err != nil {
				t.Fatalf("cv -d: %v", err)
			}
			id := strings.TrimSpace(string(out))
			wait := runCV(dir, "-wait="+id)
			wait.Env = append(wait.Env, "CV_CONFIG_HOME="+config, "T3CODE_THREAD_ID=thread-B", "T3CODE_CLI_PATH="+fakeT3)
			if err := wait.Run(); (err == nil) != (exit == 0) {
				t.Fatalf("cv -wait=%s: %v", id, err)
			}
			data, _ := os.ReadFile(calls)
			sent := strings.Contains(string(data), "cv job "+id)
			if by := collectedBy(t, dir, id); by.Valid != (exit == 0) || sent == (exit == 0) {
				t.Fatalf("collected %v, sent %t: %s", by, sent, data)
			}
		})
	}
}

// 🎯T51: after the starter times out, a later wait in the same thread
// reports the result itself. If it too stops early, keep the safety notice.
func TestLaterWaitInOriginalThread(t *testing.T) {
	for _, tc := range []struct {
		name string
		exit int
		stop bool
	}{
		{"success", 0, false},
		{"failure", 7, false},
		{"interrupted", 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newMachine(t)
			_, sock := m.startDaemon()
			fakeT3, calls := fakeT3Logger(t)
			thread := []string{"T3CODE_THREAD_ID=thread-A", "T3CODE_CLI_PATH=" + fakeT3}
			dir := m.project("")
			start := m.cvWithSock(dir, sock, "-d", "-wait", "--", "sh", "-c",
				"while [ ! -f go ]; do sleep 0.05; done; exit "+strconv.Itoa(tc.exit))
			start.Env = append(start.Env, thread...)
			out, err := start.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := start.Start(); err != nil {
				t.Fatal(err)
			}
			line, err := bufio.NewReader(out).ReadString('\n')
			if err != nil {
				t.Fatal(err)
			}
			id := strings.TrimSpace(line)
			t.Cleanup(func() { m.cvWithSock(dir, sock, "-cancel", id).Run() })
			stop := func(cmd *exec.Cmd) {
				t.Helper()
				if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
					t.Fatal(err)
				}
				_ = cmd.Wait()
				if code := cmd.ProcessState.ExitCode(); code != 128+int(syscall.SIGTERM) {
					t.Fatalf("stopped wait exited %d", code)
				}
			}
			stop(start)
			db, err := sql.Open("sqlite3", filepath.Join(m.root, "state", "ledger.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			held := func() bool {
				var until int64
				return db.QueryRow("SELECT held_up_ms FROM job_notify WHERE job_id = ?", id).Scan(&until) == nil && until > 0
			}
			if held() {
				t.Fatal("starter left its hold behind")
			}
			wait := m.cvWithSock(dir, sock, "-wait", id)
			wait.Env = append(wait.Env, thread...)
			var stderr bytes.Buffer
			wait.Stderr = &stderr
			if err := wait.Start(); err != nil {
				t.Fatal(err)
			}
			waitFor(t, "later wait to hold the pending notice", held)
			if tc.stop {
				stop(wait)
			}
			if err := os.WriteFile(filepath.Join(dir, "go"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if !tc.stop {
				_ = wait.Wait()
				state := "done"
				if tc.exit != 0 {
					state = "failed"
				}
				if wait.ProcessState.ExitCode() != tc.exit || !strings.Contains(stderr.String(), "cv: job "+id+" "+state+"\n") {
					t.Fatalf("wait exited %d, stderr %q", wait.ProcessState.ExitCode(), stderr.String())
				}
			}
			var by sql.NullInt64
			waitFor(t, "notice to be handled", func() bool {
				return db.QueryRow("SELECT collected_by FROM job_notify WHERE job_id = ? AND sent_at IS NOT NULL", id).Scan(&by) == nil
			})
			data, err := os.ReadFile(calls)
			if tc.stop {
				if by.Valid || err != nil || strings.Count(string(data), "thread send thread-A") != 1 || !strings.Contains(string(data), "cv job "+id+" done") {
					t.Fatalf("lost safety notice: collected_by=%v calls=%q err=%v", by, data, err)
				}
			} else if !by.Valid || by.Int64 != int64(wait.Process.Pid) || !os.IsNotExist(err) {
				t.Fatalf("wanted collection by %d, got %v, calls=%q err=%v", wait.Process.Pid, by, data, err)
			}
		})
	}
}

// Without cvd the wait itself tries to deliver before returning. Even a
// finished job's pending notice must stay held until the final write.
func TestLaterWaitReportsBeforeCollecting(t *testing.T) {
	for _, broken := range []bool{false, true} {
		t3, calls := fakeT3Logger(t)
		dir := project(t, "!work:\n    while [ ! -f go ]; do sleep 0.05; done\n")
		start := runCV(dir, "-d", "work")
		start.Env = append(start.Env, "T3CODE_THREAD_ID=thread-A", "T3CODE_CLI_PATH="+t3)
		out, err := start.Output()
		if err != nil {
			t.Fatal(err)
		}
		id := strings.TrimSpace(string(out))
		t.Cleanup(func() { runCV(dir, "-cancel", id).Run() })
		wait := runCV(dir, "-wait="+id)
		wait.Env = append(wait.Env, "T3CODE_THREAD_ID=thread-A")
		if broken {
			readOnly, err := os.Open(os.DevNull)
			if err != nil {
				t.Fatal(err)
			}
			defer readOnly.Close()
			wait.Stderr = readOnly
		}
		if err := wait.Start(); err != nil {
			t.Fatal(err)
		}
		db, err := sql.Open("sqlite3", filepath.Join(dir, ".registry", "ledger.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		waitFor(t, "wait to hold the notice", func() bool {
			var held int64
			return db.QueryRow("SELECT held_up_ms FROM job_notify WHERE job_id = ?", id).Scan(&held) == nil && held > 0
		})
		if err := os.WriteFile(filepath.Join(dir, "go"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		err = wait.Wait()
		by := collectedBy(t, dir, id)
		data, readErr := os.ReadFile(calls)
		if broken {
			if err == nil || by.Valid || strings.Count(string(data), "thread send thread-A") != 1 {
				t.Fatalf("failed report: wait=%v collected_by=%v calls=%q", err, by, data)
			}
		} else if err != nil || !by.Valid || by.Int64 != int64(wait.Process.Pid) || !os.IsNotExist(readErr) {
			t.Fatalf("successful report: wait=%v collected_by=%v calls=%q", err, by, data)
		}
	}
}

// -wait takes exactly one id when it stands alone, and none with -d.
func TestWaitFlagForms(t *testing.T) {
	dir := project(t, "!ok:\n    true\n")
	for _, args := range [][]string{{"-wait"}, {"-wait", "1", "2"}, {"-d", "-wait=7", "ok"}} {
		cmd := runCV(dir, args...)
		_ = cmd.Run()
		if code := cmd.ProcessState.ExitCode(); code != 2 {
			t.Errorf("cv %q exited %d, want 2", args, code)
		}
	}
}
