// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The fake runner is this test binary, started by a script standing in for ssh.
func TestRunnerHelperProcess(t *testing.T) {
	mode := os.Getenv("CV_TEST_RUNNER")
	if mode == "" {
		return
	}
	if mode == "real" {
		if err := ServeRunnerStdio(os.Getenv("CV_TEST_RUNNER_ROOT"), os.Stdin, os.Stdout); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	status := 0
	for n := 0; ; n++ {
		var req runnerRequest
		if readRunnerFrame(os.Stdin, &req) != nil {
			os.Exit(0)
		}
		if req.Action == "cancel" {
			_ = os.WriteFile(os.Getenv("CV_TEST_RUNNER_ROOT")+"/cancelled", nil, 0o600)
		}
		var reply runnerReply
		switch mode {
		case "busy":
			reply = runnerReply{Busy: true}
		case "locked":
			reply = runnerReply{Busy: true, Locked: true}
		case "failing", "flood":
			switch {
			case req.Action == "cancel":
				reply = runnerReply{State: JobCancelled}
			case req.Action == "start":
				reply = runnerReply{State: JobRunning}
			case status == 0:
				status++ // unknown submission: send the snapshot
			case mode == "failing":
				reply = runnerReply{Error: "boom"}
			case status < 7: // past the cap; polls after it wait a second each
				status++
				tail := "\x1b]0;forged\x07\x1b[2J\r\u009b1m\xff"
				chunk := strings.Repeat("y", runnerLogChunk-len(tail)) + tail
				reply = runnerReply{State: JobRunning, Log: []byte(chunk)}
			default:
				reply = runnerReply{State: JobDone}
			}
		}
		// A test that fails must not leave a helper answering forever.
		if n > 200 {
			os.Exit(3)
		}
		if sendRunnerFrame(os.Stdout, &reply) != nil {
			os.Exit(0)
		}
	}
}

func fakeSSH(t *testing.T, script string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ssh")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	old := runnerSSHPath
	runnerSSHPath = path
	t.Cleanup(func() { runnerSSHPath = old })
}

func fakeRunner(t *testing.T, mode, root string) {
	t.Helper()
	fakeSSH(t, "CV_TEST_RUNNER="+mode+" CV_TEST_RUNNER_ROOT='"+root+"' exec '"+os.Args[0]+"' -test.run='^TestRunnerHelperProcess$'")
}

func shorten[T any](t *testing.T, v *T, to T) {
	t.Helper()
	old := *v
	*v = to
	t.Cleanup(func() { *v = old })
}

// runnerJob makes this process the coordinator of a runner leg and returns
// the job and project directories, and a function running the leg with its
// output captured. The leg is abandoned, and the test failed, after limit.
func runnerJob(t *testing.T) (job string, run func(limit time.Duration) (int, error, string)) {
	t.Helper()
	root := t.TempDir()
	t.Setenv("CV_STATE_HOME", filepath.Join(root, "state"))
	t.Setenv("CV_CONFIG_HOME", filepath.Join(root, "config"))
	project := filepath.Join(root, "project")
	jobs, err := JobsHome()
	if err != nil {
		t.Fatal(err)
	}
	job = filepath.Join(jobs, "7")
	for _, dir := range []string{job, project, filepath.Join(root, "config")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	physical, err := filepath.EvalSymlinks(project)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, "cvfile"), []byte("!t:\n    true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeJSONFile(filepath.Join(job, "job.json"), &Job{ID: "7", Dir: physical, Submission: "leg", Runner: "r"}); err != nil {
		t.Fatal(err)
	}
	if err := writeJSONFile(filepath.Join(root, "config", "runners.json"), map[string]runnerConfig{
		"r": {Destination: "fixture", Command: "fixture", Projects: []string{physical}},
	}); err != nil {
		t.Fatal(err)
	}
	shorten(t, &currentJobID, "7")
	return job, func(limit time.Duration) (int, error, string) {
		t.Helper()
		out, err := os.CreateTemp(root, "log")
		if err != nil {
			t.Fatal(err)
		}
		oldOut, oldErr := os.Stdout, os.Stderr
		os.Stdout, os.Stderr = out, out
		type result struct {
			code int
			err  error
		}
		done := make(chan result, 1)
		go func() {
			code, err := RunRunnerLeg("r", physical, []string{"t"}, []string{"cvfile"})
			done <- result{code, err}
		}()
		var r result
		select {
		case r = <-done:
		case <-time.After(limit):
			os.Stdout, os.Stderr = oldOut, oldErr
			t.Fatalf("the runner leg was still waiting after %s", limit)
		}
		os.Stdout, os.Stderr = oldOut, oldErr
		data, err := os.ReadFile(out.Name())
		if err != nil {
			t.Fatal(err)
		}
		return r.code, r.err, string(data)
	}
}

// slotJob starts a job in a runner workspace slot and reserves the slot for it.
func slotJob(t *testing.T, script string) (root, project, submission string, job *Job) {
	t.Helper()
	root = t.TempDir()
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("CV_STATE_HOME", filepath.Join(root, "state"))
	project, submission = hashString("project"), hashString("leg")
	slot := filepath.Join(root, "workspaces", project)
	if err := os.MkdirAll(filepath.Join(slot, "tree"), 0o700); err != nil {
		t.Fatal(err)
	}
	job, err = StartJob(&StartJobArgs{Exe: buildCV(t), Dir: filepath.Join(slot, "tree"), Args: []string{"--", "sh", "-c", script}, Env: os.Environ(), Submission: submission})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = CancelJob(job.ID) })
	for name, v := range map[string]any{"active.json": submission, submission + ".json": runnerSyncRecord{}} {
		if err := writeJSONFile(filepath.Join(slot, name), v); err != nil {
			t.Fatal(err)
		}
	}
	return root, project, submission, job
}

func TestCancelIsConfirmedDespiteALargeRemoteLog(t *testing.T) {
	root, project, submission, job := slotJob(t, `head -c 4000000 /dev/zero; touch written; sleep 60`)
	tree := filepath.Join(root, "workspaces", project, "tree")
	for deadline := time.Now().Add(time.Minute); !fileExists(filepath.Join(tree, "written")); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the job wrote no log")
		}
	}
	fakeRunner(t, "real", root)
	start := time.Now()
	err := cancelRunnerLeg(runnerConfig{Destination: "fixture", Command: "fixture"},
		runnerRequest{Version: runnerProtocol, Project: project, Submission: submission})
	if err != nil {
		t.Fatalf("after %s: %v", time.Since(start), err)
	}
	if st, err := JobStatusOf(job.ID); err != nil || st.State != JobCancelled {
		t.Fatalf("remote job %+v, %v", st, err)
	}
}

func TestFailedLegCancelsTheRemoteJob(t *testing.T) {
	_, run := runnerJob(t)
	remote := t.TempDir()
	fakeRunner(t, "failing", remote)
	_, err, out := run(time.Minute)
	if err == nil || !strings.Contains(err.Error(), "boom") || strings.Contains(err.Error(), "unconfirmed") {
		t.Fatalf("error %v", err)
	}
	if !fileExists(filepath.Join(remote, "cancelled")) || !strings.Contains(out, "confirmed the remote job is no longer running") {
		t.Fatalf("remote job was not cancelled:\n%s", out)
	}
}

func TestStaleReservationNeedsWatchedSilence(t *testing.T) {
	root, project, submission, job := slotJob(t, `sleep 60`)
	shorten(t, &runnerReclaimGrace, 300*time.Millisecond)
	shorten(t, &runnerObservationGap, 100*time.Millisecond)
	slot := filepath.Join(root, "workspaces", project)
	active := filepath.Join(slot, "active.json")
	ledger, err := OpenLedger("")
	if err != nil {
		t.Fatal(err)
	}
	defer ledger.Close()
	ask := func(submission string) runnerReply {
		t.Helper()
		reply, err := handleRunnerRequest(root, ledger, &runnerRequest{Version: runnerProtocol, Project: project, Submission: submission, Action: "status"}, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		return reply
	}
	later := hashString("later")
	// The clock jumps an hour: sleep, or a WSL resync.
	jump := func() {
		t.Helper()
		then := time.Now().Add(-time.Hour)
		if err := os.Chtimes(active, then, then); err != nil {
			t.Fatal(err)
		}
	}
	jump()
	if reply := ask(later); !reply.Busy || reply.Reclaimed {
		t.Fatalf("reclaimed on the first stale look: %+v", reply)
	}
	time.Sleep(2 * runnerReclaimGrace) // nobody watched: this is not silence
	if reply := ask(later); !reply.Busy || reply.Reclaimed {
		t.Fatalf("an unwatched gap counted as silence: %+v", reply)
	}
	// The owner checks in again, which starts the count over.
	ask(submission)
	info, err := os.Stat(active)
	if err != nil || time.Since(info.ModTime()) > time.Minute {
		t.Fatalf("the owner's request left no heartbeat: %v, %v", info.ModTime(), err)
	}
	jump()
	start := time.Now()
	for {
		reply := ask(later)
		if reply.Reclaimed {
			break
		}
		if time.Since(start) > time.Minute {
			t.Fatal("an abandoned reservation was never reclaimed")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if watched := time.Since(start); watched < runnerReclaimGrace {
		t.Fatalf("reclaimed after %s", watched)
	}
	dir, err := jobDir(job.ID)
	if err != nil {
		t.Fatal(err)
	}
	log, err := os.ReadFile(filepath.Join(dir, "log"))
	if err != nil || !strings.Contains(string(log), "reclaimed") {
		t.Fatalf("the cancelled job does not say why: %q, %v", log, err)
	}
}

func TestRunnerOutputIsCappedAndCannotDriveTheTerminal(t *testing.T) {
	_, run := runnerJob(t)
	shorten(t, &runnerLogCap, 200<<10)
	fakeRunner(t, "flood", t.TempDir())
	code, err, out := run(time.Minute)
	if code != 0 || err != nil {
		t.Fatalf("exit %d, %v", code, err)
	}
	if len(out) > 210<<10 {
		t.Errorf("log is %d bytes, cap %d", len(out), runnerLogCap)
	}
	if !strings.Contains(out, "further runner output is not kept") {
		t.Errorf("the log does not say it was cut: %q", out[max(0, len(out)-300):])
	}
	if i := strings.IndexAny(out, "\x1b\x07\r\u009b"); i >= 0 {
		t.Errorf("control sequence reached the log at %d", i)
	}
	if !strings.Contains(out, `\x1b]0;forged`) {
		t.Error("escaped output is not visible")
	}
}

func TestLockedRunnerWorkspaceHasABound(t *testing.T) {
	_, run := runnerJob(t)
	shorten(t, &runnerLockWait, 2*time.Second)
	fakeRunner(t, "locked", t.TempDir())
	_, err, _ := run(time.Minute)
	if err == nil || !strings.Contains(err.Error(), "lock") {
		t.Fatalf("error %v", err)
	}
}

func TestCancelNeverStartedLeg(t *testing.T) {
	for _, mode := range []string{"busy", "unreachable"} {
		t.Run(mode, func(t *testing.T) {
			job, run := runnerJob(t)
			if mode == "busy" {
				fakeRunner(t, mode, t.TempDir())
			} else {
				fakeSSH(t, "exit 255")
			}
			time.AfterFunc(time.Second, func() { _ = os.WriteFile(filepath.Join(job, runnerCancelFile), nil, 0o600) })
			code, err, _ := run(20 * time.Second)
			if code != 130 || err != nil {
				t.Fatalf("exit %d, %v", code, err)
			}
		})
	}
}

func TestLockedWorkspaceRepliesLocked(t *testing.T) {
	root := t.TempDir()
	t.Setenv("CV_STATE_HOME", filepath.Join(root, "state"))
	project := hashString("project")
	slot := filepath.Join(root, "workspaces", project)
	if err := os.MkdirAll(slot, 0o700); err != nil {
		t.Fatal(err)
	}
	lock, err := os.Create(filepath.Join(slot, "lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	ledger, err := OpenLedger("")
	if err != nil {
		t.Fatal(err)
	}
	defer ledger.Close()
	reply, err := handleRunnerRequest(root, ledger, &runnerRequest{Version: runnerProtocol, Project: project, Submission: hashString("x"), Action: "status"}, nil, io.Discard)
	if err != nil || !reply.Busy || !reply.Locked {
		t.Fatalf("reply %+v, %v", reply, err)
	}
}

func TestRunnerConnectionErrorIsShown(t *testing.T) {
	_, run := runnerJob(t)
	shorten(t, &runnerWait, 2*time.Second)
	// wsl.exe reports a wrong distro name on stdout, in UTF-16.
	fakeSSH(t, `printf 'N\000o\000 \000s\000u\000c\000h\000 \000d\000i\000s\000t\000r\000o\000'; printf 'ssh \033[2J warning\n' >&2; exit 1`)
	_, err, out := run(time.Minute)
	if err == nil || !strings.Contains(err.Error(), "No such distro") || !strings.Contains(err.Error(), "warning") {
		t.Fatalf("error %v", err)
	}
	if !strings.Contains(out, "No such distro") || strings.Contains(out, "\x1b") {
		t.Fatalf("log %q", out)
	}
}

func TestEscapeRunnerOutput(t *testing.T) {
	for _, tc := range []struct {
		in, out string
		final   bool
		used    int
	}{
		{in: "a\tb\r\nc\rd\n", out: "a\tb\nc\nd\n", used: 9},
		{in: "é\x1b\x7f\u009b", out: `é\x1b\x7f\u009b`, used: 6},
		{in: "x\xc3", out: "x", used: 1},
		{in: "x\xc3", out: `x\xc3`, final: true, used: 2},
		{in: "x\r", out: "x", used: 1},
	} {
		out, used := escapeRunnerOutput([]byte(tc.in), tc.final)
		if string(out) != tc.out || used != tc.used {
			t.Errorf("%q: %q, used %d; want %q, %d", tc.in, out, used, tc.out, tc.used)
		}
	}
}
