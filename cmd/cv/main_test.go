// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

// These tests run the built cv binary, because what they check — what a
// second cv process finds after the first one failed or was killed — only
// exists across processes.

package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

var cvBin string

// outsideWorld lists the variables through which a cv process reaches
// beyond its test: the caller's T3 thread, a webhook, a running daemon.
// The suite starts thousands of cv processes, and each would otherwise
// inherit them. On 2026-12-05 a soak run from an agent's thread posted a
// "job done" message into that thread for every detached job it started.
// A test that wants one of these sets it on its own command.
var outsideWorld = []string{
	"T3CODE_THREAD_ID",
	"T3CODE_CLI_PATH",
	"CV_WEBHOOK_URL",
	"CV_WEBHOOK_TOKEN",
	"CV_DAEMON_SOCKET",
	// Recorded as a job's origin. A test that wants one sets it, so the
	// session or cv job running the suite does not show up in its jobs.
	"CLAUDE_CODE_SESSION_ID",
	"CODEX_THREAD_ID",
	"CV_JOB_ID",
	// A job the suite submits is guarded only where a test asks.
	"CV_GUARDED",
	"CV_GUARD_SHELL",
}

func TestMain(m *testing.M) {
	for _, name := range outsideWorld {
		if err := os.Unsetenv(name); err != nil {
			fmt.Fprintf(os.Stderr, "clearing %s: %v\n", name, err)
			os.Exit(1)
		}
	}
	dir, err := os.MkdirTemp("", "cv-bin-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	cvBin = filepath.Join(dir, "cv")
	ssh := filepath.Join(dir, "ssh-fixture")
	// The last argument is the configured runner command. The fixture
	// executes a single file from the test's temporary directory.
	if err := os.WriteFile(ssh, []byte("#!/bin/sh\nfor command do :; done\nexec \"$command\"\n"), 0o700); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	buildArgs := []string{"build", "-ldflags", "-X github.com/marcelocantos/cv.runnerSSHPath=" + ssh, "-o", cvBin, "."}
	out, err := exec.Command("go", buildArgs...).CombinedOutput()
	if err != nil && strings.Contains(string(out), "go-build") && strings.Contains(string(out), "no such file or directory") {
		// Another process cleared the shared Go build cache mid-build.
		out, err = exec.Command("go", buildArgs...).CombinedOutput()
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "building cv: %v\n%s", err, out)
		os.Exit(1)
	}
	// A cv the suite starts without a state home of its own gets this one,
	// never the machine's: a ledger migrated by the cv under test cannot be
	// read by the cv that is installed.
	os.Setenv("CV_STATE_HOME", filepath.Join(dir, "state"))
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

func TestTheSuiteCannotReachTheOutsideWorld(t *testing.T) {
	for _, name := range outsideWorld {
		if value, set := os.LookupEnv(name); set {
			t.Errorf("%s=%q is set; every cv the suite starts would inherit it", name, value)
		}
	}
}

// ownRegistry covers every CLI launch, including nested jobs and a caller
// that dies before printing an id. Only test-created state homes belong here.
func ownRegistry(t *testing.T, state string) {
	t.Helper()
	t.Cleanup(func() {
		if _, err := os.Stat(filepath.Join(state, "jobs")); os.IsNotExist(err) {
			return
		}
		run := func(args ...string) ([]byte, error) {
			cmd := exec.Command(cvBin, args...)
			cmd.Dir = state
			cmd.Env = append(os.Environ(), "CV_STATE_HOME="+state)
			return cmd.Output()
		}
		out, err := run("-status", "-json")
		if err != nil {
			t.Errorf("listing test jobs: %v", err)
			return
		}
		var jobs []struct{ ID, State string }
		if err := json.Unmarshal(out, &jobs); err != nil {
			t.Errorf("reading test jobs: %v", err)
			return
		}
		for _, job := range jobs {
			if job.State == "running" {
				if _, err := run("-cancel", job.ID); err != nil {
					// It may have finished between status and cancel.
					var now []struct{ State string }
					if out, e := run("-status", "-json", job.ID); e != nil || json.Unmarshal(out, &now) != nil || len(now) != 1 || now[0].State == "running" {
						t.Errorf("cancelling test job %s: %v", job.ID, err)
					}
				}
			}
		}
	})
}

// project is a directory holding one cvfile.
func project(t *testing.T, cvfile string) string {
	t.Helper()
	dir := t.TempDir()
	ownRegistry(t, filepath.Join(dir, ".registry"))
	if err := os.WriteFile(filepath.Join(dir, "cvfile"), []byte(cvfile), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// runCV returns a command running the built binary in dir. Its job
// registry is a directory inside dir, so tests never see each other's
// jobs or the user's.
func runCV(dir string, args ...string) *exec.Cmd {
	cmd := exec.Command(cvBin, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "CV_STATE_HOME="+filepath.Join(dir, ".registry"))
	return cmd
}

// logCount returns how many lines of dir/log.txt equal line.
func logCount(t *testing.T, dir, line string) int {
	t.Helper()
	data, _ := os.ReadFile(filepath.Join(dir, "log.txt"))
	n := 0
	for _, l := range strings.Split(string(data), "\n") {
		if l == line {
			n++
		}
	}
	return n
}

// testWaitLimit bounds a wait for something that should happen, so that a
// hang fails with a message. It is far longer than any such wait takes: a
// tighter bound fails on a loaded machine and proves nothing more.
const testWaitLimit = 2 * time.Minute

// waitFor polls until cond holds.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	waitForWithin(t, testWaitLimit, what, cond)
}

// waitForWithin is waitFor with the caller's own limit.
func waitForWithin(t *testing.T, limit time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(limit)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %v waiting for %s", limit, what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestSucceededRulesStayDoneAfterAFailedBuild(t *testing.T) {
	dir := project(t, `
all.txt: good.txt bad.txt
    cat $inputs > $target

good.txt:
    echo good >> log.txt
    echo good > $target

bad.txt: good.txt
    echo bad >> log.txt
    test -f allow
    echo bad > $target
`)
	if out, err := runCV(dir, "-j", "1").CombinedOutput(); err == nil {
		t.Fatalf("first build succeeded, want bad.txt to fail\n%s", out)
	}
	if err := os.WriteFile(filepath.Join(dir, "allow"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := runCV(dir, "-j", "1").CombinedOutput(); err != nil {
		t.Fatalf("second build: %v\n%s", err, out)
	}
	if good, bad := logCount(t, dir, "good"), logCount(t, dir, "bad"); good != 1 || bad != 2 {
		t.Fatalf("good.txt built %d times and bad.txt %d, want 1 and 2", good, bad)
	}
}

func TestCompletedRulesSurviveAKilledBuild(t *testing.T) {
	dir := project(t, `
!last [once]: file.txt first
    echo last-start >> log.txt
    test -f go || sleep 60
    echo last-done >> log.txt

file.txt:
    echo file >> log.txt
    echo file > $target

!first [once]:
    echo first >> log.txt
`)
	cmd := runCV(dir, "last")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	killed := false
	kill := func() {
		if !killed {
			killed = true
			syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			cmd.Wait()
		}
	}
	defer kill()

	// The file rule is saved on a delay, so wait for it to reach the
	// database rather than only for the slow task to start.
	stateFile := filepath.Join(dir, ".cv", "state.json")
	waitFor(t, "last to start with file.txt recorded", func() bool {
		data, _ := os.ReadFile(stateFile)
		return logCount(t, dir, "last-start") == 1 && strings.Contains(string(data), `"file.txt"`)
	})
	kill()

	if err := os.WriteFile(filepath.Join(dir, "go"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := runCV(dir, "last").CombinedOutput(); err != nil {
		t.Fatalf("build after the kill: %v\n%s", err, out)
	}
	for line, want := range map[string]int{"first": 1, "file": 1, "last-start": 2, "last-done": 1} {
		if got := logCount(t, dir, line); got != want {
			t.Errorf("%q ran %d times, want %d", line, got, want)
		}
	}
}

func TestStateFileIsNeverLeftPartial(t *testing.T) {
	dir := project(t, `
!t [once]:
    true
`)
	if out, err := runCV(dir, "t").CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	entries, err := os.ReadDir(filepath.Join(dir, ".cv"))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp-") {
			t.Errorf("temporary state file %s left behind", e.Name())
		}
	}
}

// 🎯T2.11: a `go install …@vX.Y.Z` build reports the module version.
func TestModuleVersionIsReported(t *testing.T) {
	for in, want := range map[string]string{
		"v0.20.0":                               "v0.20.0",
		"v0.20.1-0.20261210040916-fcf3ba4a1b2c": "v0.20.1-0.20261210040916-fcf3ba4a1b2c",
		"(devel)":                               "dev",
		"":                                      "dev",
	} {
		if got := moduleVersion(in); got != want {
			t.Errorf("moduleVersion(%q) = %q, want %q", in, got, want)
		}
	}
}

// 🎯T2.1: `cv && echo dirty > $target && cv` rebuilds the target.
func TestATargetEditedOutsideTheBuildIsRebuilt(t *testing.T) {
	dir := project(t, `
out.txt: in.txt
    echo built >> log.txt
    cp $input $target
`)
	if err := os.WriteFile(filepath.Join(dir, "in.txt"), []byte("source\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, step := range []string{"build", "rebuild"} {
		if out, err := runCV(dir).CombinedOutput(); err != nil {
			t.Fatalf("%s: %v\n%s", step, err, out)
		}
		if step == "build" {
			if err := os.WriteFile(filepath.Join(dir, "out.txt"), []byte("dirty\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	if n := logCount(t, dir, "built"); n != 2 {
		t.Fatalf("out.txt built %d times, want 2", n)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "out.txt")); string(got) != "source\n" {
		t.Fatalf("out.txt = %q, want it restored", got)
	}
}

// 🎯T2.8: the shipped binary, run with -C from another directory, builds
// in that directory and saves its state there, so the next run is a no-op.
func TestTheCLIBuildsInDashCAndSavesItsState(t *testing.T) {
	dir := project(t, `
out.txt: in.txt
    echo built >> log.txt
    cp $input $target
`)
	if err := os.WriteFile(filepath.Join(dir, "in.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	elsewhere := t.TempDir()
	for range 2 {
		if out, err := runCV(elsewhere, "-C", dir, "out.txt").CombinedOutput(); err != nil {
			t.Fatalf("cv -C %s out.txt: %v\n%s", dir, err, out)
		}
	}
	if got, err := os.ReadFile(filepath.Join(dir, "out.txt")); err != nil || string(got) != "hello\n" {
		t.Fatalf("out.txt = %q, %v; want it built in the -C directory", got, err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".cv", "state.json")); err != nil {
		t.Fatalf("no state saved in the -C directory: %v", err)
	}
	if n := logCount(t, dir, "built"); n != 1 {
		t.Fatalf("out.txt built %d times in two runs, want 1: the first run's state was not kept", n)
	}
	if entries, _ := os.ReadDir(elsewhere); len(entries) > 1 {
		t.Errorf("cv wrote into the directory it was started from: %v", entries)
	}
}

// 🎯T2.6: the bash and zsh completions offer exactly cv's flags, apart
// from the internal -complete.
func TestCompletionsOfferEveryFlag(t *testing.T) {
	help, _ := exec.Command(cvBin, "-help").CombinedOutput()
	var flags []string
	for _, m := range regexp.MustCompile(`(?m)^  -([A-Za-z][A-Za-z-]*)`).FindAllStringSubmatch(string(help), -1) {
		if m[1] != "complete" {
			flags = append(flags, m[1])
		}
	}
	slices.Sort(flags)
	if len(flags) < 20 {
		t.Fatalf("read only %d flags from cv -help:\n%s", len(flags), help)
	}
	for file, pattern := range map[string]string{
		"cv.bash": `(?:^|\s)--?([A-Za-z][A-Za-z-]*)`,
		"cv.zsh":  `(?:'|\{|,|\*)--?([A-Za-z][A-Za-z-]*)`,
	} {
		data, err := os.ReadFile(filepath.Join("..", "..", "completions", file))
		if err != nil {
			t.Fatal(err)
		}
		text := string(data)
		if file == "cv.bash" {
			start := strings.Index(text, `compgen -W "`)
			end := strings.Index(text[start:], `" --`)
			text = text[start+len(`compgen -W "`) : start+end]
		}
		var offered []string
		for _, m := range regexp.MustCompile(pattern).FindAllStringSubmatch(text, -1) {
			offered = append(offered, m[1])
		}
		slices.Sort(offered)
		offered = slices.Compact(offered)
		if !slices.Equal(offered, flags) {
			t.Errorf("%s offers %v\ncv has %v", file, offered, flags)
		}
	}
}
