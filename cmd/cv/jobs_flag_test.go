// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// 🎯T48: DESIGN.md offers `cv -j8`. The attached form is the same flag as
// `-j 8`, and that number is how many recipes run at once.

func TestJobsFlagRespectsValuesAndTargets(t *testing.T) {
	// -f takes the next argument, even when that argument looks like -j8.
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "-j"), []byte("!all:\n    echo wrong > out\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "-j8"), []byte("!all:\n    echo right > out\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := runCV(dir, "-f", "-j8", "all").CombinedOutput()
	if err != nil {
		t.Fatalf("cv -f -j8: %v\n%s", err, out)
	}
	got, err := os.ReadFile(filepath.Join(dir, "out"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(got)) != "right" {
		t.Fatalf("cv -f -j8 read %q, want the file named -j8", got)
	}

	// A -j after the first target is another target, as in v0.26.0.
	// Rewriting it into -j made the failure name a different target.
	dir = project(t, "!bench:\n    echo ok > bench\n")
	out, err = runCV(dir, "bench", "-j0").CombinedOutput()
	if err == nil {
		t.Fatal("cv bench -j0 succeeded; -j0 is a target")
	}
	if !strings.Contains(string(out), "-j0") || strings.Contains(string(out), `"-j"`) {
		t.Fatalf("cv bench -j0 error = %q, want the target -j0", out)
	}
}

func TestOldDaemonAcceptsDetachedJobsFlag(t *testing.T) {
	reference := referenceBinary(t)
	state := t.TempDir()
	ownRegistry(t, state)
	sock := filepath.Join("/tmp", "cvd-j8-"+strconv.FormatInt(int64(os.Getpid()), 10)+".sock")
	t.Cleanup(func() { os.Remove(sock) })
	daemon := exec.Command(reference, "-daemon")
	daemon.Env = append(os.Environ(), "CV_STATE_HOME="+state, "CV_DAEMON_SOCKET="+sock, "CV_CONFIG_HOME="+state)
	if err := daemon.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = daemon.Process.Signal(syscall.SIGTERM)
		_, _ = daemon.Process.Wait()
	})
	deadline := time.Now().Add(testWaitLimit)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(sock); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := os.Stat(sock); err != nil {
		t.Fatal("isolated daemon did not listen")
	}

	dir := project(t, "!all:\n    echo ok > out\n")
	cmd := runCV(dir, "-d", "-no-notify", "-j8", "all")
	cmd.Env = append(cmd.Env, "CV_STATE_HOME="+state, "CV_DAEMON_SOCKET="+sock, "CV_CONFIG_HOME="+state)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("detached -j8 via the reference daemon: %v\n%s", err, out)
	}
	id := strings.TrimSpace(string(out))
	wait := runCV(dir, "-wait", id)
	wait.Env = cmd.Env
	if out, err = wait.CombinedOutput(); err != nil {
		t.Fatalf("job %s: %v\n%s", id, err, out)
	}
	got, err := os.ReadFile(filepath.Join(dir, "out"))
	if err != nil || strings.TrimSpace(string(got)) != "ok" {
		t.Fatalf("job output %q, %v", got, err)
	}
}

func TestAttachedJobsFlagRunsThatManyRecipes(t *testing.T) {
	// Four recipes. Each records its own start and end. A short write
	// appended to a file is atomic, so the log is the overlap: how many
	// were inside the recipe at once, and whether any name ran twice.
	// A mkdir lock is not: its rmdir can fail when the directory is
	// already gone, which says nothing about how many cv started.
	var b strings.Builder
	b.WriteString("all:")
	for i := 1; i <= 4; i++ {
		b.WriteString(" t" + strconv.Itoa(i))
	}
	b.WriteString("\n    echo done > all\n\n")
	for i := 1; i <= 4; i++ {
		name := "t" + strconv.Itoa(i)
		b.WriteString("!" + name + ":\n")
		b.WriteString("    echo start " + name + " >> events\n")
		b.WriteString("    sleep 0.4\n")
		b.WriteString("    echo end " + name + " >> events\n")
	}
	cvfile := b.String()

	dir := project(t, cvfile)
	out, err := runCV(dir, "-j2", "all").CombinedOutput()
	if err != nil {
		t.Fatalf("cv -j2: %v\n%s", err, out)
	}
	if max, once := recipeOverlap(t, dir); max != 2 || !once {
		t.Fatalf("-j2 overlap = %d, each once = %v; want 2 and each recipe once", max, once)
	}

	dir = project(t, cvfile)
	out, err = runCV(dir, "-j8", "all").CombinedOutput()
	if err != nil {
		t.Fatalf("cv -j8: %v\n%s", err, out)
	}
	if max, once := recipeOverlap(t, dir); max != 4 || !once {
		t.Fatalf("-j8 overlap = %d, each once = %v; want 4 (the flag was not accepted as 8) and each recipe once", max, once)
	}
}

// recipeOverlap reads events written by TestAttachedJobsFlagRunsThatManyRecipes.
// max is the most recipes inside the sleep at once. once is every t1..t4
// starting exactly one time.
func recipeOverlap(t *testing.T, dir string) (max int, once bool) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "events"))
	if err != nil {
		t.Fatal(err)
	}
	cur := 0
	seen := map[string]int{}
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		kind, name, ok := strings.Cut(line, " ")
		if !ok {
			t.Fatalf("bad event %q\n%s", line, data)
		}
		switch kind {
		case "start":
			cur++
			if cur > max {
				max = cur
			}
			seen[name]++
		case "end":
			cur--
			if cur < 0 {
				t.Fatalf("end without start:\n%s", data)
			}
		default:
			t.Fatalf("bad event %q\n%s", line, data)
		}
	}
	if cur != 0 {
		t.Fatalf("unbalanced events:\n%s", data)
	}
	once = true
	for _, name := range []string{"t1", "t2", "t3", "t4"} {
		if seen[name] != 1 {
			once = false
		}
	}
	if len(seen) != 4 {
		once = false
	}
	return max, once
}
