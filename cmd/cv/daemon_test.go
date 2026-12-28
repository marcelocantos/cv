// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/marcelocantos/cv"
	_ "github.com/mattn/go-sqlite3"
)

// startDaemon launches `cv -daemon` on machine m and waits until its
// Unix socket answers /health (i.e. a quick -status or probe succeeds).
func (m *machine) startDaemon(extraArgs ...string) (*exec.Cmd, string) {
	m.t.Helper()
	sock := filepath.Join(m.root, "cvd.sock")
	if len(sock) > 90 {
		// Keep test sockets short so macOS sun_path (104 bytes) never trips.
		tmp, err := os.CreateTemp("/tmp", "cvd-test-*")
		if err != nil {
			m.t.Fatal(err)
		}
		sock = tmp.Name() + ".sock"
		tmp.Close()
		os.Remove(tmp.Name())
		m.t.Cleanup(func() { os.Remove(sock) })
	}
	args := append([]string{"-daemon"}, extraArgs...)
	cmd := m.cv(m.root, args...)
	cmd.Env = append(cmd.Env, "CV_DAEMON_SOCKET="+sock)
	if err := cmd.Start(); err != nil {
		m.t.Fatal(err)
	}
	m.t.Cleanup(func() {
		_ = cmd.Process.Signal(syscall.SIGTERM)
		_ = cmd.Wait()
	})
	waitFor(m.t, "cv -daemon socket to appear", func() bool {
		_, err := os.Stat(sock)
		return err == nil
	})
	return cmd, sock
}

func (m *machine) cvWithSock(dir, sock string, args ...string) *exec.Cmd {
	cmd := m.cv(dir, args...)
	cmd.Env = append(cmd.Env, "CV_DAEMON_SOCKET="+sock)
	return cmd
}

func TestDaemonZeroLossRestart(t *testing.T) {
	var mu sync.Mutex
	var hooks []receivedWebhook
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var rec receivedWebhook
		_ = json.Unmarshal(body, &rec.Payload)
		mu.Lock()
		hooks = append(hooks, rec)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	m := newMachine(t)
	daemon1, sock := m.startDaemon()

	dir := m.project(`
!hold:
    touch SHARED/started
    while [ ! -e SHARED/go ]; do sleep 0.05; done
    echo finished-across-restart
`)
	out, err := m.cvWithSock(dir, sock, "-d", "-webhook", srv.URL+"/done", "hold").Output()
	if err != nil {
		t.Fatalf("cv -d via daemon: %v", err)
	}
	id := strings.TrimSpace(string(out))
	t.Cleanup(func() { m.cvWithSock(dir, sock, "-cancel", id).Run() })

	waitFor(t, "worker to start", func() bool { return m.exists("started") })

	// Start `cv -wait` BEFORE restarting the daemon: it must survive the
	// daemon restart seamlessly by falling back to ledger.db.
	waitCmd := m.cvWithSock(dir, sock, "-wait", id)
	if err := waitCmd.Start(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond)

	// Simulate an upgrade/restart of cv -daemon while the job is in flight.
	if err := daemon1.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := daemon1.Wait(); err != nil {
		t.Fatalf("daemon1 exited with error on SIGTERM: %v", err)
	}

	// The detached worker must still be running untouched.
	statusOut, err := m.cvWithSock(dir, sock, "-status").Output()
	if err != nil {
		t.Fatalf("cv -status while daemon down: %v", err)
	}
	if !strings.Contains(string(statusOut), "running") {
		t.Fatalf("job did not survive daemon shutdown:\n%s", statusOut)
	}

	// Start a fresh cv -daemon (the "upgraded" daemon).
	daemon2 := m.cvWithSock(m.root, sock, "-daemon")
	if err := daemon2.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = daemon2.Process.Signal(syscall.SIGTERM)
		_ = daemon2.Wait()
	})
	waitFor(t, "replacement daemon socket", func() bool {
		_, err := os.Stat(sock)
		return err == nil
	})

	// Let the job finish.
	m.touch("go")
	if err := waitCmd.Wait(); err != nil {
		t.Fatalf("cv -wait failed across daemon restart: %v", err)
	}
	logOut, err := m.cvWithSock(dir, sock, "-log", id).Output()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(logOut), "finished-across-restart") {
		t.Fatalf("log missing output:\n%s", logOut)
	}

	waitFor(t, "completion webhook after daemon restart", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(hooks) == 1
	})
	mu.Lock()
	defer mu.Unlock()
	if hooks[0].Payload.JobID != id || hooks[0].Payload.State != "done" {
		t.Fatalf("unexpected webhook payload: %+v", hooks[0].Payload)
	}
}

func TestDaemonInstantCrashDetectionAndWebhook(t *testing.T) {
	var mu sync.Mutex
	var hooks []receivedWebhook
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var rec receivedWebhook
		_ = json.Unmarshal(body, &rec.Payload)
		mu.Lock()
		hooks = append(hooks, rec)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	m := newMachine(t)
	_, sock := m.startDaemon()

	dir := m.project(`
!slow:
    touch SHARED/started
    sleep 60
`)
	out, err := m.cvWithSock(dir, sock, "-d", "-webhook", srv.URL+"/crash", "slow").Output()
	if err != nil {
		t.Fatalf("cv -d: %v", err)
	}
	id := strings.TrimSpace(string(out))
	waitFor(t, "slow to start", func() bool { return m.exists("started") })

	pidData, err := os.ReadFile(filepath.Join(m.root, "state", "jobs", id, "pid"))
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(pidData)))
	if err != nil {
		t.Fatal(err)
	}

	// SIGKILL the worker: the daemon's waitpid must detect it immediately
	// (NOT after the 30 s lease term) and fire the interrupted webhook.
	killed := time.Now()
	_ = syscall.Kill(-pid, syscall.SIGKILL)

	waitForWithin(t, testWaitLimit, "instant interrupted webhook from daemon", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(hooks) == 1
	})
	if elapsed := time.Since(killed); elapsed > 20*time.Second {
		t.Fatalf("daemon took %v to report crash, want immediate waitpid detection", elapsed)
	}
	mu.Lock()
	if hooks[0].Payload.JobID != id || hooks[0].Payload.State != "interrupted" {
		t.Fatalf("unexpected crash webhook: %+v", hooks[0].Payload)
	}
	mu.Unlock()
}

func TestDaemonAutoResumesInterruptedJobsOnStart(t *testing.T) {
	m := newMachine(t)
	dir := m.project(`
!work [once]:
    echo ran >> SHARED/runs
    while [ ! -e SHARED/go ]; do sleep 0.05; done
    touch SHARED/done
`)
	// Start a job without a daemon, then kill it and simulate a reboot/lapse
	// by setting its lease's boot_id to an old boot in ledger.db.
	id := m.detach(dir, "work")
	waitFor(t, "work to start", func() bool { return m.exists("runs") })
	pidData, err := os.ReadFile(filepath.Join(m.root, "state", "jobs", id, "pid"))
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(pidData)))
	_ = syscall.Kill(-pid, syscall.SIGKILL)

	db, err := sql.Open("sqlite3", filepath.Join(m.root, "state", "ledger.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE lease SET boot_id = 'old-boot-before-reboot' WHERE pool = ? AND ended_at IS NULL`, "job:"+id); err != nil {
		t.Fatal(err)
	}
	db.Close()

	// Allow the resumed job to complete, then start cv -daemon.
	m.touch("go")
	_, _ = m.startDaemon()

	waitFor(t, "daemon to auto-resume and finish interrupted job", func() bool {
		return m.exists("done")
	})
}

func TestResumeRefusalPreservesStandingAndDoesNotBlockOtherJobs(t *testing.T) {
	for _, mode := range []string{"direct", "daemon"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			m := newMachine(t)
			sock := ""
			if mode == "daemon" {
				_, sock = m.startDaemon()
			}
			run := func(args ...string) *exec.Cmd { return m.cvWithSock(m.root, sock, args...) }
			finish := func(args ...string) string {
				out, err := run(append([]string{"-d", "--", "/usr/bin/true"}, args...)...).Output()
				if err != nil {
					t.Fatal(err)
				}
				id := strings.TrimSpace(string(out))
				if out, err := run("-wait", id).CombinedOutput(); err != nil {
					t.Fatalf("wait for job %s: %v\n%s", id, err, out)
				}
				return id
			}
			ended := finish("--api-key=canary-ended")
			blocked := finish("--api-key=canary-blocked")
			ready := finish()
			for _, id := range []string{blocked, ready} {
				// An ended lease with no result is the on-disk state after a crash.
				if err := os.Remove(filepath.Join(m.root, "state", "jobs", id, "result")); err != nil {
					t.Fatal(err)
				}
			}
			if out, err := run("-resume", ended).CombinedOutput(); err == nil || !strings.Contains(string(out), "secret arguments no longer available") {
				t.Fatalf("explicit resume of job %s: %v\n%s", ended, err, out)
			}
			out, err := run("-status", "-json", ended).Output()
			if err != nil {
				t.Fatal(err)
			}
			var jobs []cv.JobStatus
			if err := json.Unmarshal(out, &jobs); err != nil {
				t.Fatal(err)
			}
			if len(jobs) != 1 {
				t.Errorf("status returned %d jobs, want one", len(jobs))
			} else if jobs[0].State != cv.JobDone {
				t.Errorf("job %s is %s, want done", ended, jobs[0].State)
			}

			resume := run("-resume")
			var stderr bytes.Buffer
			resume.Stderr = &stderr
			out, err = resume.Output()
			if err == nil || !strings.Contains(stderr.String(), "job "+blocked+": secret arguments no longer available") {
				t.Errorf("bulk resume did not identify blocked job %s: %v\n%s", blocked, err, &stderr)
			}
			if got := strings.TrimSpace(string(out)); got != ready {
				t.Errorf("bulk resume printed %q, want job %s", got, ready)
			} else if out, err := run("-wait", ready).CombinedOutput(); err != nil {
				t.Errorf("resumed job %s did not finish: %v\n%s", ready, err, out)
			}
			db, err := sql.Open("sqlite3", filepath.Join(m.root, "state", "ledger.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			for _, id := range []string{ended, blocked} {
				var launches int
				err := db.QueryRow(`SELECT COUNT(*) FROM lease WHERE pool = ?`, "job:"+id).Scan(&launches)
				if err != nil || launches != 1 {
					t.Errorf("refused job %s has %d launches, want 1 (query error: %v)", id, launches, err)
				}
			}
		})
	}
}

func TestDaemonRefusesSecondInstance(t *testing.T) {
	m := newMachine(t)
	_, sock := m.startDaemon()

	out, err := m.cvWithSock(m.root, sock, "-daemon").CombinedOutput()
	if err == nil || !strings.Contains(string(out), "already running") {
		t.Fatalf("second daemon should fail with already running, got err=%v out=%s", err, out)
	}
}

func TestAdhocCommandRunsWithoutCvfileAndRespectsPoolAndPriority(t *testing.T) {
	m := newMachine(t)
	emptyDir := t.TempDir() // deliberately has NO cvfile

	// Synchronous ad-hoc command preserving exit code and args with flags.
	out, err := m.cv(emptyDir, "--", "sh", "-c", "printf '%s:%s' \"$1\" \"$2\"", "sh", "-n", "hello world").Output()
	if err != nil {
		t.Fatalf("adhoc sync command: %v", err)
	}
	if string(out) != "-n:hello world" {
		t.Fatalf("adhoc output = %q, want %q", string(out), "-n:hello world")
	}

	// Detached ad-hoc commands sharing exclusive pool "lab" with priority.
	holdOut, err := m.cv(emptyDir, "-d", "-pool", "lab", "--", "sh", "-c",
		"touch "+m.shared("holding")+" && while [ ! -e "+m.shared("go")+" ]; do sleep 0.05; done").Output()
	if err != nil {
		t.Fatalf("detach adhoc hold: %v", err)
	}
	holdID := strings.TrimSpace(string(holdOut))
	t.Cleanup(func() { m.cv(emptyDir, "-cancel", holdID).Run() })
	waitFor(t, "adhoc holder to acquire pool", func() bool { return m.exists("holding") })

	lowOut, err := m.cv(emptyDir, "-d", "-pool", "lab", "--", "sh", "-c", "echo low >> "+m.shared("order")).Output()
	if err != nil {
		t.Fatalf("detach adhoc low: %v", err)
	}
	lowID := strings.TrimSpace(string(lowOut))
	waitFor(t, "low adhoc waiter to queue", func() bool {
		log, _ := m.cv(emptyDir, "-log", lowID).Output()
		return strings.Contains(string(log), `waiting for pool "lab"`)
	})

	highOut, err := m.cv(emptyDir, "-d", "-pool", "lab", "-priority", "5", "--", "sh", "-c", "echo high >> "+m.shared("order")).Output()
	if err != nil {
		t.Fatalf("detach adhoc high: %v", err)
	}
	highID := strings.TrimSpace(string(highOut))
	waitFor(t, "high adhoc waiter to queue", func() bool {
		log, _ := m.cv(emptyDir, "-log", highID).Output()
		return strings.Contains(string(log), `waiting for pool "lab"`)
	})

	m.touch("go")
	for _, id := range []string{holdID, lowID, highID} {
		code, log := m.wait(emptyDir, id)
		if code != 0 {
			t.Fatalf("adhoc job %s exited %d:\n%s", id, code, log)
		}
	}
	if got := strings.Join(m.lines("order"), " "); got != "high low" {
		t.Fatalf("adhoc priority order = %q, want %q", got, "high low")
	}
}

func TestPoolsAndStatusJSONQueries(t *testing.T) {
	m := newMachine(t)
	m.pools("lab: 1\nunity: 2\n")

	holderDir := m.project(holdUntilGo)
	waiterDir := m.project("!use [pool: lab]:\n    touch SHARED/used\n")

	holdID := m.detach(holderDir, "hold")
	waitFor(t, "holder to take lab", func() bool { return m.exists("holding") })

	waitOut, err := m.cv(waiterDir, "-d", "-priority", "5", "use").Output()
	if err != nil {
		t.Fatalf("detach waiter: %v", err)
	}
	waitID := strings.TrimSpace(string(waitOut))
	t.Cleanup(func() { m.cv(waiterDir, "-cancel", waitID).Run() })
	waitFor(t, "waiter to queue on lab", func() bool {
		log, _ := m.cv(waiterDir, "-log", waitID).Output()
		return strings.Contains(string(log), `waiting for pool "lab"`)
	})

	// Check `cv -pools -json`.
	poolsRaw, err := m.cv(holderDir, "-pools", "-json").Output()
	if err != nil {
		t.Fatalf("cv -pools -json: %v", err)
	}
	var pools []cv.PoolSnapshot
	if err := json.Unmarshal(poolsRaw, &pools); err != nil {
		t.Fatalf("parse -pools -json: %v\n%s", err, poolsRaw)
	}
	if len(pools) != 2 || pools[0].Name != "lab" || pools[1].Name != "unity" {
		t.Fatalf("unexpected pools: %+v", pools)
	}
	lab := pools[0]
	if lab.Size != 1 || len(lab.Holders) != 1 || len(lab.Waiters) != 1 {
		t.Fatalf("unexpected lab pool snapshot: %+v", lab)
	}
	if lab.Holders[0].JobID != holdID {
		t.Errorf("lab holder job_id = %q, want %q", lab.Holders[0].JobID, holdID)
	}
	if lab.Waiters[0].JobID != waitID || lab.Waiters[0].Priority != 5 || lab.Waiters[0].QueuePos != 1 {
		t.Errorf("lab waiter snapshot = %+v, want job=%s priority=5 pos=1", lab.Waiters[0], waitID)
	}

	// Check `cv -status -json`.
	statusRaw, err := m.cv(holderDir, "-status", "-json").Output()
	if err != nil {
		t.Fatalf("cv -status -json: %v", err)
	}
	var statuses []cv.JobStatus
	if err := json.Unmarshal(statusRaw, &statuses); err != nil {
		t.Fatalf("parse -status -json: %v\n%s", err, statusRaw)
	}
	if len(statuses) != 2 {
		t.Fatalf("got %d job statuses, want 2", len(statuses))
	}
	if len(statuses[0].Leases) != 1 || statuses[0].Leases[0].State != "holding" || statuses[0].Leases[0].Pool != "lab" {
		t.Errorf("holder job leases = %+v", statuses[0].Leases)
	}
	if len(statuses[1].Leases) != 1 || statuses[1].Leases[0].State != "waiting" || statuses[1].Leases[0].Pool != "lab" {
		t.Errorf("waiter job leases = %+v", statuses[1].Leases)
	}

	// Plain `cv -status` must show hold:lab and wait:lab(#1).
	plainStatus, err := m.cv(holderDir, "-status").Output()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(plainStatus), "hold:lab") || !strings.Contains(string(plainStatus), "wait:lab(#1)") {
		t.Errorf("plain -status missing pool columns:\n%s", plainStatus)
	}

	m.touch("go")
	m.wait(holderDir, holdID)
	m.wait(waiterDir, waitID)
}
