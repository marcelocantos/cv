// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

// recordingT3 writes a t3 client that keeps each message it is sent, by
// thread, in its own file.
func recordingT3(t *testing.T) (path, dir string) {
	t.Helper()
	dir = t.TempDir()
	path = filepath.Join(dir, "t3")
	script := fmt.Sprintf("#!/bin/sh\n# t3 thread send <thread> <message>\nf=$(mktemp %s/msg.XXXXXX)\nprintf '%%s\\n%%s' \"$3\" \"$4\" > \"$f\"\n", dir)
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path, dir
}

// nudgesSent returns the nudges the recording client got for a job: every
// message but the end-of-job notice.
func nudgesSent(t *testing.T, dir, jobID string) []string {
	t.Helper()
	files, _ := filepath.Glob(filepath.Join(dir, "msg.*"))
	sort.Strings(files)
	var out []string
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		_, msg, _ := strings.Cut(string(data), "\n")
		if strings.HasPrefix(msg, "cv: job "+jobID+" ") {
			out = append(out, msg)
		}
	}
	return out
}

type impatientJob struct {
	id  string
	dir string
}

func startImpatientJob(t *testing.T, cv, dir, t3 string, args ...string) impatientJob {
	t.Helper()
	var notify *NotifySpec
	if t3 != "" {
		notify = &NotifySpec{Kind: NotifyT3, Target: "thread-worker", CLIPath: t3}
	}
	env := append(os.Environ(), "T3CODE_THREAD_ID=thread-worker")
	// What cv -d does with -expect.
	if len(args) > 1 && args[0] == "-expect" {
		env, args = WithJobExpectation(env, args[1]), args[2:]
	}
	job, cmd, _, err := startJobProcess(&StartJobArgs{Exe: cv, Dir: dir, Args: args, Env: env, Notify: notify, Submission: NewSubmissionKey()})
	if err != nil {
		t.Fatal(err)
	}
	if cmd != nil {
		go cmd.Wait()
	}
	return impatientJob{job.ID, dir}
}

func (j impatientJob) wait(t *testing.T, cv string) *JobStatus {
	t.Helper()
	st, err := WaitJob(cv, j.id)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func onlyNudge(t *testing.T, msgs []string, what string, want ...string) {
	t.Helper()
	if len(msgs) != 1 {
		t.Fatalf("%s: %d nudges, want 1: %q", what, len(msgs), msgs)
	}
	t.Logf("%s nudge:\n%s", what, msgs[0])
	for _, w := range want {
		if !strings.Contains(msgs[0], w) {
			t.Errorf("%s: nudge lacks %q:\n%s", what, w, msgs[0])
		}
	}
}

// 🎯T43: real detached jobs, judged by their own cv against their own
// expectations, nudge their thread once each, and say why.
func TestASlowJobNudgesItsThreadOnceWithItsExpectation(t *testing.T) {
	if testing.Short() {
		t.Skip("starts real jobs that run for several seconds")
	}
	cv := buildCV(t)
	t.Setenv("CV_STATE_HOME", t.TempDir())
	config := t.TempDir()
	t.Setenv("CV_CONFIG_HOME", config)
	if err := os.WriteFile(filepath.Join(config, impatienceFileName), []byte(
		"first_look: 1s\ncheck_every: 100ms\nunstated_after: 2s\nloop_iteration: 1s\nloop_window: 1h\nmin_history: 3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t3, sent := recordingT3(t)

	// Declared, and run past it: overdue, quoting the reason.
	declared := startImpatientJob(t, cv, t.TempDir(), t3, "-expect", "1s a probe that should be instant", "--", "sleep", "6")
	// Nothing declared and no history: asked what it should take.
	unstatedDir := t.TempDir()
	unstated := startImpatientJob(t, cv, unstatedDir, t3, "--", "sleep", "6")
	// An inner step past its own [expect:]; the goal's is the job's own.
	stepDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(stepDir, "cvfile"), []byte(
		"!inner [expect: 1s \"a lookup that should be instant\"]:\n    sleep 6\n\n!all [expect: 1m \"the whole check\"]: inner\n    true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	step := startImpatientJob(t, cv, stepDir, t3, "all")
	// No thread to tell: recorded, and the running job needs attention.
	unheard := startImpatientJob(t, cv, t.TempDir(), "", "--", "sleep", "8")

	deadline := time.Now().Add(time.Minute)
	for {
		st, err := JobStatusOf(unheard.id)
		if err != nil {
			t.Fatal(err)
		}
		if st.Impatience.Undelivered() {
			if st.State != JobRunning || !toMCPJob(st, "").NeedsAttention {
				t.Fatalf("unheard job: state %s, needs attention %v; want a running job needing attention", st.State, toMCPJob(st, "").NeedsAttention)
			}
			break
		}
		if st.State != JobRunning || time.Now().After(deadline) {
			t.Fatalf("unheard job %s: no undelivered nudge recorded while it ran (impatience %+v)", st.State, st.Impatience)
		}
		time.Sleep(100 * time.Millisecond)
	}

	for _, j := range []impatientJob{declared, unstated, step, unheard} {
		if st := j.wait(t, cv); st.State != JobDone {
			t.Fatalf("job %s ended %s; a nudge must not stop or fail a job", j.id, st.State)
		}
	}
	onlyNudge(t, nudgesSent(t, sent, declared.id), "declared", "`sleep 6` in", "It should take 1s (declared by -expect: \"a probe that should be instant\"); cv calls it overdue past 1s",
		"Find the cause before running it again", "fake clock")
	onlyNudge(t, nudgesSent(t, sent, unstated.id), "unstated", "no expectation is stated", "What should it take?", "[expect: 6m \"why\"]")
	onlyNudge(t, nudgesSent(t, sent, step.id), "step", "`cv all` in", "step `inner`", "\"a lookup that should be instant\"")
	if msgs := nudgesSent(t, sent, unheard.id); len(msgs) != 0 {
		t.Fatalf("a job with no thread sent %q", msgs)
	}
	st, err := JobStatusOf(declared.id)
	if err != nil {
		t.Fatal(err)
	}
	if ji := st.Impatience; ji == nil || ji.Expectation == nil || !ji.Expectation.Declared || len(ji.Nudges) != 1 || !ji.Nudges[0].Delivered || ji.Nudges[0].Thread != "thread-worker" {
		t.Fatalf("declared job's record: %+v", st.Impatience)
	}

	// The same command, from the same thread, is asked once, not every run.
	again := startImpatientJob(t, cv, unstatedDir, t3, "--", "sleep", "6")
	again.wait(t, cv)
	if msgs := nudgesSent(t, sent, again.id); len(msgs) != 0 {
		t.Fatalf("the unstated question was asked again: %q", msgs)
	}

	// The third long run of one command from one thread is a loop; the
	// fourth, in the same burst, says nothing more. The declared time keeps
	// the other nudges out of the way.
	loopDir := t.TempDir()
	loopArgs := []string{"-expect", "1m a stand-in for a slow gate", "--", "sleep", "2.5"}
	var loops []impatientJob
	for i := 0; i < 4; i++ {
		j := startImpatientJob(t, cv, loopDir, t3, loopArgs...)
		if st := j.wait(t, cv); st.State != JobDone {
			t.Fatalf("loop run %d ended %s", i+1, st.State)
		}
		loops = append(loops, j)
	}
	for i, j := range loops {
		msgs := nudgesSent(t, sent, j.id)
		switch i {
		case 2:
			onlyNudge(t, msgs, "third run", "is run 3 of", "one turn of a fix-and-check loop should cost about 1s",
				"Stated expectation for one run: 1m", "run the full gate once, at the end")
		default:
			if len(msgs) != 0 {
				t.Fatalf("loop run %d nudged: %q", i+1, msgs)
			}
		}
	}

	// Each job's own end-of-job notice is sent after its end is visible;
	// let the last ones land before the recorder's directory goes.
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(100 * time.Millisecond) {
		files, _ := filepath.Glob(filepath.Join(sent, "msg.*"))
		n := 0
		for _, f := range files {
			if data, err := os.ReadFile(f); err == nil && strings.Contains(string(data), "\ncv job ") {
				n++
			}
		}
		if n == 8 || time.Now().After(deadline) {
			break
		}
	}
}
