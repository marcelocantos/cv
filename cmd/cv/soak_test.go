// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

// TestMultiProcessSoak drives the built cv binary through at least 1,000
// real-time lease cycles across at least 8 concurrent cv processes sharing
// one ledger.db and one cv -daemon (restarted live mid-soak), verifying:
//
//   - P1: independent recipe event logs never exceed any pool's configured
//     size, and every pool reaches full configured concurrency.
//   - P4: mixed priorities and concurrent arrivals complete with zero
//     starvation or deadlocks.
//   - P5: ledger.db retains every row (COUNT(*) == MAX(id)), zero open
//     leases remain after completion, and every end_reason is valid.
//   - P10: concurrent [preempt: kill] holders on an exclusive pool are dead
//     before the preempting high-priority recipe runs, and re-queue cleanly.
//   - Zero-loss daemon restarts: in-flight detached jobs and `cv -wait`
//     processes survive live SIGTERM restarts of `cv -daemon`.
//   - Concurrent `cv -status -json` and `cv -pools -json` readers succeed
//     under sustained write contention.
//
// Gated on CV_SOAK=1 so `go test ./...` remains fast; run via `cv soak` or:
//
//	CV_SOAK=1 go test ./cmd/cv -run TestMultiProcessSoak -v -count=1 -timeout 20m
func TestMultiProcessSoak(t *testing.T) {
	if os.Getenv("CV_SOAK") == "" {
		t.Skip("set CV_SOAK=1 to run the 1,000-cycle multi-process soak harness")
	}

	totalCycles := envInt("CV_SOAK_CYCLES", 1000)
	workers := envInt("CV_SOAK_WORKERS", 12)
	if totalCycles < 1000 {
		t.Fatalf("CV_SOAK_CYCLES=%d is below the 1,000-cycle minimum", totalCycles)
	}
	if workers < 8 {
		t.Fatalf("CV_SOAK_WORKERS=%d is below the 8-process minimum", workers)
	}

	m := newMachine(t)
	poolSizes := map[string]int{
		"solo": 1,
		"trio": 3,
		"quad": 4,
	}
	m.pools("solo: 1\ntrio: 3\nquad: 4\npreempt_pool: 1\n")

	// Prepare a short Unix socket path so macOS 104-byte sun_path never trips.
	sock := filepath.Join(m.root, "cvd.sock")
	if len(sock) > 90 {
		tmp, err := os.CreateTemp("/tmp", "cvd-soak-*")
		if err != nil {
			t.Fatal(err)
		}
		sock = tmp.Name() + ".sock"
		tmp.Close()
		os.Remove(tmp.Name())
		t.Cleanup(func() { os.Remove(sock) })
	}

	var daemonMu sync.Mutex
	var activeDaemon *exec.Cmd
	startSoakDaemon := func() (*exec.Cmd, error) {
		cmd := m.cv(m.root, "-daemon")
		cmd.Env = append(cmd.Env, "CV_DAEMON_SOCKET="+sock)
		if err := cmd.Start(); err != nil {
			return nil, err
		}
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(sock); err == nil {
				return cmd, nil
			}
			time.Sleep(25 * time.Millisecond)
		}
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return nil, fmt.Errorf("cv -daemon did not create %s within 10s", sock)
	}

	d0, err := startSoakDaemon()
	if err != nil {
		t.Fatalf("initial daemon start: %v", err)
	}
	activeDaemon = d0
	t.Cleanup(func() {
		daemonMu.Lock()
		d := activeDaemon
		activeDaemon = nil
		daemonMu.Unlock()
		if d != nil {
			_ = d.Process.Signal(syscall.SIGTERM)
			_ = d.Wait()
		}
	})

	// One project directory per worker so workers behave as independent
	// projects sharing one machine ledger and never contend on .cv/state.json.
	workerDirs := make([]string, workers)
	for w := range workers {
		workerDirs[w] = m.project(`
!solo [pool: solo]:
    printf 'start %s\n' "$$SOAK_ID" >> SHARED/events-solo.log
    sleep 0.01
    printf 'end %s\n' "$$SOAK_ID" >> SHARED/events-solo.log

!trio [pool: trio]:
    printf 'start %s\n' "$$SOAK_ID" >> SHARED/events-trio.log
    sleep 0.03
    printf 'end %s\n' "$$SOAK_ID" >> SHARED/events-trio.log

!quad [pool: quad]:
    printf 'start %s\n' "$$SOAK_ID" >> SHARED/events-quad.log
    sleep 0.03
    printf 'end %s\n' "$$SOAK_ID" >> SHARED/events-quad.log
`)
	}

	startedAt := time.Now()
	var (
		nextCycle     atomic.Int64
		completed     atomic.Int64
		daemonRestart atomic.Int64
		preemptRounds atomic.Int64
		jsonProbes    atomic.Int64
		stopBg        = make(chan struct{})

		errMu sync.Mutex
		errs  []string
	)
	recordErr := func(format string, args ...any) {
		msg := fmt.Sprintf(format, args...)
		errMu.Lock()
		if len(errs) < 20 {
			errs = append(errs, msg)
		}
		errMu.Unlock()
	}

	// Background goroutine 1: live zero-loss restarts of cv -daemon every 3s.
	var bgWG sync.WaitGroup
	bgWG.Add(1)
	go func() {
		defer bgWG.Done()
		ticker := time.NewTicker(3 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-stopBg:
				return
			case <-ticker.C:
				daemonMu.Lock()
				cur := activeDaemon
				if cur == nil {
					daemonMu.Unlock()
					return
				}
				if err := cur.Process.Signal(syscall.SIGTERM); err != nil {
					daemonMu.Unlock()
					recordErr("daemon SIGTERM failed: %v", err)
					return
				}
				if err := cur.Wait(); err != nil {
					daemonMu.Unlock()
					recordErr("daemon exited with error on SIGTERM: %v", err)
					return
				}
				next, err := startSoakDaemon()
				if err != nil {
					activeDaemon = nil
					daemonMu.Unlock()
					recordErr("daemon restart failed: %v", err)
					return
				}
				activeDaemon = next
				daemonMu.Unlock()
				daemonRestart.Add(1)
			}
		}
	}()

	// Background goroutine 2: concurrent [preempt: kill] stress on preempt_pool.
	preemptLowDir := m.project(`
!bg [once] [pool: preempt_pool] [preempt: kill]:
    echo $$$$ > SHARED/preempt-holder.pid
    touch SHARED/preempt-holding
    while [ ! -e SHARED/preempt-go ]; do
        sleep 0.05
    done
`)
	preemptHighDir := m.project(`
!urgent [pool: preempt_pool]:
    if [ -e SHARED/preempt-holder.pid ]; then
        pid=$$(cat SHARED/preempt-holder.pid)
        if kill -0 "$$pid" 2>/dev/null; then
            echo "still-alive $$pid" >> SHARED/preempt-violations
        fi
    fi
    sleep 0.1
    touch SHARED/preempt-go
`)
	bgWG.Add(1)
	go func() {
		defer bgWG.Done()
		for round := range 5 {
			select {
			case <-stopBg:
				return
			default:
			}
			_ = os.Remove(m.shared("preempt-holding"))
			_ = os.Remove(m.shared("preempt-go"))
			_ = os.Remove(m.shared("preempt-holder.pid"))
			// Force the [once] rule to run fresh each round by removing .cv.
			_ = os.RemoveAll(filepath.Join(preemptLowDir, ".cv"))

			lowCmd := m.cvWithSock(preemptLowDir, sock, "bg")
			if err := lowCmd.Start(); err != nil {
				recordErr("preempt round %d: start low: %v", round, err)
				return
			}
			// Wait until low holds preempt_pool.
			deadline := time.Now().Add(15 * time.Second)
			for !m.exists("preempt-holding") && time.Now().Before(deadline) {
				time.Sleep(25 * time.Millisecond)
			}
			if !m.exists("preempt-holding") {
				_ = lowCmd.Process.Kill()
				_ = lowCmd.Wait()
				recordErr("preempt round %d: low never took preempt_pool", round)
				return
			}

			if out, err := m.cvWithSock(preemptHighDir, sock, "-priority", "10", "urgent").CombinedOutput(); err != nil {
				_ = lowCmd.Process.Kill()
				_ = lowCmd.Wait()
				recordErr("preempt round %d: high failed: %v\n%s", round, err, out)
				return
			}
			if err := lowCmd.Wait(); err != nil {
				recordErr("preempt round %d: low failed after re-queue: %v", round, err)
				return
			}
			preemptRounds.Add(1)
		}
	}()

	// Background goroutine 3: continuous JSON status & pool queries under load.
	bgWG.Add(1)
	go func() {
		defer bgWG.Done()
		ticker := time.NewTicker(300 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stopBg:
				return
			case <-ticker.C:
				out, err := m.cvWithSock(workerDirs[0], sock, "-status", "-json").Output()
				if err != nil {
					recordErr("cv -status -json failed: %v", err)
					continue
				}
				var jobs []map[string]any
				if err := json.Unmarshal(out, &jobs); err != nil {
					recordErr("cv -status -json invalid JSON: %v\n%s", err, out)
					continue
				}
				out, err = m.cvWithSock(workerDirs[0], sock, "-pools", "-json").Output()
				if err != nil {
					recordErr("cv -pools -json failed: %v", err)
					continue
				}
				var pools []map[string]any
				if err := json.Unmarshal(out, &pools); err != nil {
					recordErr("cv -pools -json invalid JSON: %v\n%s", err, out)
					continue
				}
				jsonProbes.Add(1)
			}
		}
	}()

	// Main worker pool: `workers` concurrent OS processes executing real-time
	// lease cycles until `totalCycles` are completed.
	quadLog := m.shared("events-quad.log")
	var workerWG sync.WaitGroup
	for w := range workers {
		workerWG.Add(1)
		go func(workerID int) {
			defer workerWG.Done()
			rng := rand.New(rand.NewPCG(uint64(20261202+workerID), uint64(workerID+1)))
			dir := workerDirs[workerID]
			for {
				cycle := int(nextCycle.Add(1))
				if cycle > totalCycles {
					return
				}
				soakID := fmt.Sprintf("w%d-c%d", workerID, cycle)
				prio := strconv.Itoa(rng.IntN(11))

				// Pick pool: 20% solo (size 1), 40% trio (size 3), 40% quad (size 4).
				roll := rng.IntN(10)
				pool := "quad"
				switch {
				case roll < 2:
					pool = "solo"
				case roll < 6:
					pool = "trio"
				}

				// Pick execution path:
				//   - 50% direct `cv -priority P <pool>`
				//   - 30% detached `cv -d -priority P <pool>` via daemon + `cv -wait`
				//   - 20% ad-hoc `cv [-d] -pool quad -priority P -- sh -c ...`
				mode := rng.IntN(10)
				if mode >= 8 && pool == "quad" {
					script := fmt.Sprintf("printf 'start %%s\\n' %s >> %s && sleep 0.03 && printf 'end %%s\\n' %s >> %s",
						soakID, quadLog, soakID, quadLog)
					if mode == 9 {
						cmd := m.cvWithSock(dir, sock, "-d", "-pool", "quad", "-priority", prio, "--", "sh", "-c", script)
						jobID, stderr, err := runDetachCmd(cmd)
						if err != nil {
							recordErr("cycle %s ad-hoc -d failed: %v\nstdout=%q\nstderr=%s", soakID, err, jobID, stderr)
							continue
						}
						waitCmd := m.cvWithSock(dir, sock, "-wait", jobID)
						if wOut, err := waitCmd.CombinedOutput(); err != nil {
							logOut, _ := m.cvWithSock(dir, sock, "-log", jobID).CombinedOutput()
							recordErr("cycle %s ad-hoc -wait %s failed: %v\nwait:\n%s\nlog:\n%s", soakID, jobID, err, wOut, logOut)
							continue
						}
					} else {
						if out, err := m.cvWithSock(dir, sock, "-pool", "quad", "-priority", prio, "--", "sh", "-c", script).CombinedOutput(); err != nil {
							recordErr("cycle %s ad-hoc direct failed: %v\n%s", soakID, err, out)
							continue
						}
					}
				} else if mode >= 5 {
					cmd := m.cvWithSock(dir, sock, "-d", "-priority", prio, pool)
					cmd.Env = append(cmd.Env, "SOAK_ID="+soakID)
					jobID, stderr, err := runDetachCmd(cmd)
					if err != nil {
						recordErr("cycle %s cv -d %s failed: %v\nstdout=%q\nstderr=%s", soakID, pool, err, jobID, stderr)
						continue
					}
					waitCmd := m.cvWithSock(dir, sock, "-wait", jobID)
					if wOut, err := waitCmd.CombinedOutput(); err != nil {
						logOut, _ := m.cvWithSock(dir, sock, "-log", jobID).CombinedOutput()
						recordErr("cycle %s cv -wait %s (%s) failed: %v\nwait:\n%s\nlog:\n%s", soakID, jobID, pool, err, wOut, logOut)
						continue
					}
				} else {
					cmd := m.cvWithSock(dir, sock, "-priority", prio, pool)
					cmd.Env = append(cmd.Env, "SOAK_ID="+soakID)
					if out, err := cmd.CombinedOutput(); err != nil {
						recordErr("cycle %s cv %s failed: %v\n%s", soakID, pool, err, out)
						continue
					}
				}
				completed.Add(1)
			}
		}(w)
	}

	workerWG.Wait()
	close(stopBg)
	bgWG.Wait()

	// Stop daemon cleanly before inspecting final ledger state.
	daemonMu.Lock()
	if activeDaemon != nil {
		_ = activeDaemon.Process.Signal(syscall.SIGTERM)
		_ = activeDaemon.Wait()
		activeDaemon = nil
	}
	daemonMu.Unlock()

	errMu.Lock()
	if len(errs) > 0 {
		t.Fatalf("soak encountered %d runtime error(s); first errors:\n%s", len(errs), strings.Join(errs, "\n---\n"))
	}
	errMu.Unlock()

	if got := int(completed.Load()); got != totalCycles {
		t.Fatalf("completed %d cycles, want %d", got, totalCycles)
	}

	// 1. Verify P1 independently from the event logs written by the recipes.
	totalObserved := 0
	var poolSummary []string
	for _, pool := range []string{"solo", "trio", "quad"} {
		size := poolSizes[pool]
		data, err := os.ReadFile(m.shared("events-" + pool + ".log"))
		if err != nil {
			t.Fatalf("reading independent event log for %s: %v", pool, err)
		}
		active := map[string]bool{}
		most, count := 0, 0
		for i, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
			if line == "" {
				continue
			}
			fields := strings.Fields(line)
			if len(fields) != 2 {
				t.Fatalf("pool %s event log line %d malformed (torn write?): %q", pool, i+1, line)
			}
			kind, id := fields[0], fields[1]
			switch kind {
			case "start":
				if active[id] {
					t.Fatalf("pool %s duplicate start for %s at line %d", pool, id, i+1)
				}
				active[id] = true
				count++
				if len(active) > most {
					most = len(active)
				}
				if len(active) > size {
					t.Fatalf("P1 VIOLATION: pool %s (size %d) had %d concurrent holders at line %d (active=%v)",
						pool, size, len(active), i+1, active)
				}
			case "end":
				if !active[id] {
					t.Fatalf("pool %s end without start for %s at line %d", pool, id, i+1)
				}
				delete(active, id)
			default:
				t.Fatalf("pool %s unknown event %q at line %d", pool, kind, i+1)
			}
		}
		if len(active) != 0 {
			t.Fatalf("pool %s has %d unclosed starts: %v", pool, len(active), active)
		}
		if most < size {
			t.Fatalf("pool %s reached max concurrency %d < size %d (soak did not saturate pool)", pool, most, size)
		}
		totalObserved += count
		poolSummary = append(poolSummary, fmt.Sprintf("%s=%d(max=%d/%d)", pool, count, most, size))
	}
	if totalObserved != totalCycles {
		t.Fatalf("independent recipe logs recorded %d cycles, want %d", totalObserved, totalCycles)
	}

	// 2. Verify P10: zero preemption overlap violations.
	if m.exists("preempt-violations") {
		data, _ := os.ReadFile(m.shared("preempt-violations"))
		t.Fatalf("P10 VIOLATION: preempted holder still alive when high-priority started:\n%s", data)
	}
	if preemptRounds.Load() == 0 {
		t.Fatal("expected at least 1 preemption round to complete during soak")
	}
	if daemonRestart.Load() < 2 {
		t.Fatalf("expected at least 2 live daemon restarts during soak, got %d", daemonRestart.Load())
	}

	// 3. Verify P5 and clean release directly in ledger.db. A user pool's
	// rows carry its name as written; a job's liveness rows are "job:<id>".
	ledgerPath := filepath.Join(m.root, "state", "ledger.db")
	db, err := sql.Open("sqlite3", ledgerPath)
	if err != nil {
		t.Fatalf("open ledger.db: %v", err)
	}
	defer db.Close()

	var totalRows, maxID, poolRows, jobRows, openRows, badReasons, revokedRows int
	if err := db.QueryRow(`SELECT COUNT(*), COALESCE(MAX(id), 0) FROM lease`).Scan(&totalRows, &maxID); err != nil {
		t.Fatalf("query lease count: %v", err)
	}
	if totalRows != maxID {
		t.Fatalf("P5 VIOLATION: ledger has %d rows but MAX(id) = %d (rows were deleted)", totalRows, maxID)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM lease WHERE pool NOT LIKE 'job:%'`).Scan(&poolRows); err != nil {
		t.Fatalf("query pool rows: %v", err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM lease WHERE pool LIKE 'job:%'`).Scan(&jobRows); err != nil {
		t.Fatalf("query job rows: %v", err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM lease WHERE ended_at IS NULL`).Scan(&openRows); err != nil {
		t.Fatalf("query open rows: %v", err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM lease WHERE end_reason NOT IN ('released', 'revoked', 'lapsed')`).Scan(&badReasons); err != nil {
		t.Fatalf("query bad reasons: %v", err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM lease WHERE pool = 'preempt_pool' AND end_reason = 'revoked'`).Scan(&revokedRows); err != nil {
		t.Fatalf("query revoked rows: %v", err)
	}

	if poolRows < totalCycles {
		t.Fatalf("ledger recorded only %d pool leases, want >= %d", poolRows, totalCycles)
	}
	if openRows != 0 {
		t.Fatalf("ledger has %d unclosed leases after soak completed", openRows)
	}
	if badReasons != 0 {
		t.Fatalf("ledger has %d rows with invalid end_reason", badReasons)
	}
	if revokedRows < 1 {
		t.Fatalf("expected at least 1 revoked lease on preempt_pool, got %d", revokedRows)
	}

	elapsed := time.Since(startedAt)
	t.Logf("SOAK PASSED: %d recipe cycles across %d concurrent cv processes in %v (%.1f cycles/s) | pools: %s | ledger rows=%d (pool=%d job=%d revoked=%d) | daemon restarts=%d | preempt rounds=%d | json probes=%d | violations=0",
		totalObserved, workers, elapsed.Round(time.Millisecond), float64(totalObserved)/elapsed.Seconds(),
		strings.Join(poolSummary, ", "),
		totalRows, poolRows, jobRows, revokedRows,
		daemonRestart.Load(), preemptRounds.Load(), jsonProbes.Load())
}

func runDetachCmd(cmd *exec.Cmd) (jobID, stderr string, err error) {
	var errBuf bytes.Buffer
	cmd.Stderr = &errBuf
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), errBuf.String(), err
}

func envInt(name string, def int) int {
	v := os.Getenv(name)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return def
	}
	return n
}
