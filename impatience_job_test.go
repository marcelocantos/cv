// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

func TestAnInvestigatedFloorGapEscalatesAndClears(t *testing.T) {
	if testing.Short() {
		t.Skip("runs two rounds of detached jobs past their floor")
	}
	cv := buildCV(t)
	t.Setenv("CV_STATE_HOME", t.TempDir())
	config := t.TempDir()
	t.Setenv("CV_CONFIG_HOME", config)
	writeFile(t, filepath.Join(config, impatienceFileName), "first_look: 100ms\ncheck_every: 50ms\n")
	t3, sent := recordingT3(t)
	t.Setenv("T3CODE_CLI_PATH", t3)
	repo := t.TempDir()
	const baseline = `{"rules":{"gate":{"floor":"1s","reason":"one local check"},"inner":{"floor":"1s","reason":"one local lookup"}}}`
	gitRepo(t, repo, map[string]string{
		"cvfile":               "!gate:\n    if test -f slow; then sleep 4; fi\n\n!outer: inner\n    true\n\n!inner:\n    sleep 4\n",
		"cvfile.baseline.json": baseline,
	})
	slow := filepath.Join(repo, "slow")
	writeFile(t, slow, "")
	cs := mcpSession(t)
	attention := func() []mcpJob {
		t.Helper()
		var out jobsOutput
		callTool(t, cs, "cv_jobs", map[string]any{"attention": true}, &out)
		return out.Jobs
	}
	command := func(args ...string) string {
		t.Helper()
		cmd := exec.Command(cv, args...)
		cmd.Dir = repo
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("cv %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	first := startImpatientJob(t, cv, repo, t3, "gate")
	firstInner := startImpatientJob(t, cv, repo, t3, "outer")
	for _, j := range []impatientJob{first, firstInner} {
		if st := j.wait(t, cv); st.State != JobDone {
			t.Fatalf("job %s ended as %s", j.id, st.State)
		}
		onlyNudge(t, nudgesSent(t, sent, j.id), "floor gap", "its floor of 1s", "cv -no-cause "+j.id)
	}
	if jobs := attention(); len(jobs) != 0 {
		t.Fatalf("unanswered overruns went to attention: %+v", jobs)
	}
	const note = "Checked CPU and lock waits; no cause found"
	for _, j := range []impatientJob{first, firstInner} {
		answer := command("-no-cause", j.id, "-note", note)
		if !strings.Contains(answer, note) || !strings.Contains(answer, "1s floor") {
			t.Fatalf("answer lacks the note or measured floor: %s", answer)
		}
		t.Log(answer)
	}
	if jobs := attention(); len(jobs) != 0 {
		t.Fatalf("answers escalated before a repeat: %+v", jobs)
	}
	if err := os.Remove(slow); err != nil {
		t.Fatal(err)
	}
	command("-resume", first.id)
	if st := first.wait(t, cv); st.Attempts != 2 || st.State != JobDone {
		t.Fatalf("resumed job has %d attempts and state %s", st.Attempts, st.State)
	}
	writeFile(t, slow, "")
	second := startImpatientJob(t, cv, repo, t3, "gate")
	secondInner := startImpatientJob(t, cv, repo, t3, "outer")
	for _, j := range []impatientJob{second, secondInner} {
		if st := j.wait(t, cv); st.State != JobDone {
			t.Fatalf("job %s ended as %s", j.id, st.State)
		}
	}
	cases := map[string]struct {
		rule, answered string
		step           bool
	}{
		second.id:      {"gate", first.id, false},
		secondInner.id: {"inner", firstInner.id, true},
	}
	jobs := attention()
	if len(jobs) != len(cases) {
		t.Fatalf("attention = %+v; want the two recurrent gaps", jobs)
	}
	for _, j := range jobs {
		want := cases[j.ID]
		if len(j.Gaps) != 1 || !j.NeedsAttention {
			t.Fatalf("job %s: want one gap needing attention, got %+v", j.ID, j)
		}
		g := j.Gaps[0]
		d, err := time.ParseDuration(g.Actual)
		if g.Rule != want.rule || g.Step != want.step || g.AnsweredJob != want.answered || g.Note != note ||
			g.Floor != "1s" || g.Ratio < 4 || err != nil || d < 4*time.Second {
			t.Fatalf("job %s: unexpected gap %+v", j.ID, g)
		}
		t.Logf("attention: job %s, %s took %s over %s (%s), answer from job %s: %s",
			j.ID, g.Rule, g.Actual, g.Floor, times(g.Ratio), g.AnsweredJob, g.Note)
		var detail jobOutput
		callTool(t, cs, "cv_job", map[string]any{"id": j.ID}, &detail)
		if !detail.Job.NeedsAttention || len(detail.Job.Gaps) != 1 || detail.Job.Gaps[0] != g {
			t.Fatalf("cv_job %s disagrees with cv_jobs: %+v", j.ID, detail.Job)
		}
	}
	if err := os.Remove(slow); err != nil {
		t.Fatal(err)
	}
	dryRun := startImpatientJob(t, cv, repo, t3, "-n", "gate")
	if st := dryRun.wait(t, cv); st.State != JobDone {
		t.Fatalf("dry run ended as %s", st.State)
	}
	if jobs := attention(); len(jobs) != 2 {
		t.Fatalf("dry run changed attention: %+v", jobs)
	}
	fast := startImpatientJob(t, cv, repo, t3, "gate")
	if st := fast.wait(t, cv); st.State != JobDone {
		t.Fatalf("fast gate ended as %s", st.State)
	}
	if jobs := attention(); len(jobs) != 1 || jobs[0].ID != secondInner.id {
		t.Fatalf("only the inner step should need attention after a fast gate: %+v", jobs)
	}
	t.Logf("job %s finished within the limit; gate cleared", fast.id)
	cvfile := filepath.Join(repo, "cvfile")
	b, err := LoadBaseline(cvfile)
	if err != nil {
		t.Fatal(err)
	}
	b.rule("inner").Changes = []BaselineChange{{
		At: "2099-01-01T00:00:00Z", Field: acceptedGap, From: "0s", To: "0s", Reason: "unrelated entry",
	}}
	if err := writeBaseline(cvfile+BaselineSuffix, b); err != nil {
		t.Fatal(err)
	}
	gitIn(t, repo, "commit", "-qam", "Record an unrelated future entry")
	if jobs := attention(); len(jobs) != 1 || jobs[0].ID != secondInner.id {
		t.Fatalf("a future entry with unrelated measurements cleared attention: %+v", jobs)
	}
	const reason = "The owner accepts the lookup time"
	t.Log(command("-baseline", "-accept-gap", "inner", "-reason", reason))
	b, err = LoadBaseline(cvfile)
	if err != nil {
		t.Fatal(err)
	}
	r := b.rule("inner")
	if r.Floor != "1s" || len(r.Changes) != 2 || r.Changes[1].Field != acceptedGap ||
		r.Changes[1].Reason != reason || r.Changes[1].From != "1s" || r.Changes[1].To == "" ||
		r.Changes[1].Target != "inner" || !r.Changes[1].Step || r.Changes[1].Job != secondInner.id {
		t.Fatalf("baseline must record the accepted time and reason: %+v", r)
	}
	command("-baseline-check")
	if jobs := attention(); len(jobs) != 1 || jobs[0].ID != secondInner.id {
		t.Fatalf("draft acceptance cleared attention: %+v", jobs)
	}
	gitIn(t, repo, "commit", "-qam", "Accept the measured inner time")
	command("-baseline-check")
	if jobs := attention(); len(jobs) != 0 {
		t.Fatalf("attention after acceptance: %+v", jobs)
	}
	t.Log("attention: empty after acceptance")
}

func TestGapAcceptanceMatchesTheMeasuredTargetAndTime(t *testing.T) {
	now := time.Date(2026, time.December, 16, 12, 0, 0, 0, time.UTC)
	gap := activeGap{
		job: "42", answer: gapAnswer{At: now.Add(-time.Hour)}, measuredAt: now.Add(-time.Minute),
		run: floorRun{Floor: Floor{Rule: "lookup", Min: time.Second}, Target: "lookup", Step: true, Actual: 4 * time.Second},
	}
	valid := gap.acceptance(acceptedGap, now.Add(-time.Second), "reviewed the measurement")
	if !gap.accepted([]BaselineChange{valid}, acceptedGap, now) {
		t.Fatal("the measured observation was rejected")
	}
	for _, tc := range []struct {
		name string
		edit func(*BaselineChange)
	}{
		{"future", func(c *BaselineChange) { c.At = "2099-01-01T00:00:00Z" }},
		{"before observation", func(c *BaselineChange) { c.At = now.Add(-2 * time.Minute).Format(time.RFC3339Nano) }},
		{"another rule", func(c *BaselineChange) { c.Field = acceptedGap + ":other" }},
		{"another target", func(c *BaselineChange) { c.Target = "sibling" }},
		{"whole job", func(c *BaselineChange) { c.Step = false }},
		{"another job", func(c *BaselineChange) { c.Job = "43" }},
		{"different floor", func(c *BaselineChange) { c.From = "2s" }},
		{"different actual", func(c *BaselineChange) { c.To = "5s" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entry := valid
			tc.edit(&entry)
			if gap.accepted([]BaselineChange{entry}, acceptedGap, now) {
				t.Fatalf("unrelated entry closed the gap: %+v", entry)
			}
		})
	}
}

func TestAcceptanceOfRunningMeasurementReopensOnSlowerCompletion(t *testing.T) {
	t.Setenv("CV_STATE_HOME", t.TempDir())
	home, err := JobsHome()
	if err != nil {
		t.Fatal(err)
	}
	repo := t.TempDir()
	file := filepath.Join(repo, "cvfile.baseline.json")
	now := time.Now()
	run := floorRun{
		Floor:  Floor{Min: time.Second, Rule: "gate", File: file},
		Target: "gate", Actual: 4 * time.Second, Limit: 3 * time.Second,
	}
	answered := gapAnswer{At: now.Add(-time.Minute), Note: "Checked waits", Run: run}
	gap := activeGap{job: "2", run: run, answer: answered, measuredAt: now.Add(-30 * time.Second)}
	b := &Baseline{Rules: map[string]*BaselineRule{"gate": {
		Floor: "1s", Reason: "one check",
		Changes: []BaselineChange{gap.acceptance(acceptedGap, now.Add(-20*time.Second), "accepted the running measurement")},
	}}}
	if err := writeBaseline(file, b); err != nil {
		t.Fatal(err)
	}
	gitRepo(t, repo, nil)
	firstDir := filepath.Join(home, "1")
	if err := os.MkdirAll(firstDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeJSONFile(run.scope().answerPath(firstDir), &answered); err != nil {
		t.Fatal(err)
	}
	first := &JobStatus{Job: Job{ID: "1", Created: now.Add(-2 * time.Minute)}, State: JobDone,
		Impatience: &JobImpatience{Nudges: []JobNudge{{Run: &run}}}}
	second := &JobStatus{Job: Job{ID: "2", Created: now.Add(-40 * time.Second)}, State: JobRunning,
		Impatience: &JobImpatience{Nudges: []JobNudge{{At: gap.measuredAt, Run: &run}}}}
	jobs := []*JobStatus{first, second}
	if open := activeGaps(jobs); len(open) != 0 {
		t.Fatalf("an accepted running measurement still needs attention: %+v", open)
	}
	final := run
	final.Actual = 12 * time.Second
	second.State, second.Finished = JobDone, now.Add(-10*time.Second)
	if open := activeGaps(jobs); len(open) != 1 || !open[run.scope()].measuredAt.IsZero() {
		t.Fatalf("a completed job without an elapsed measurement should still need attention: %+v", open)
	}
	second.Impatience.FloorRuns = []floorRun{run}
	if open := activeGaps(jobs); len(open) != 0 {
		t.Fatalf("the exact accepted measurement should still count: %+v", open)
	}
	second.Impatience.FloorRuns = []floorRun{final}
	if open := activeGaps(jobs); len(open) != 1 || open[run.scope()].run.Actual != final.Actual {
		t.Fatalf("finishing at %s should reopen the episode: %+v", final.Actual, open)
	}
}

func TestGapSurvivesBaselineRemovalThroughASymlink(t *testing.T) {
	t.Setenv("CV_STATE_HOME", t.TempDir())
	home, err := JobsHome()
	if err != nil {
		t.Fatal(err)
	}
	repo := t.TempDir()
	gitRepo(t, repo, map[string]string{
		"cvfile":               "!gate:\n    true\n",
		"cvfile.baseline.json": `{"rules":{"gate":{"floor":"1s","reason":"one local check"}}}`,
	})
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(repo, alias); err != nil {
		t.Fatal(err)
	}
	run := floorRun{
		Floor:  Floor{File: filepath.Join(alias, "cvfile.baseline.json"), Rule: "gate", Min: time.Second},
		Target: "gate", Actual: 4 * time.Second, Limit: 3 * time.Second,
	}
	now := time.Now()
	firstDir := filepath.Join(home, "1")
	if err := os.MkdirAll(firstDir, 0o700); err != nil {
		t.Fatal(err)
	}
	key := run.scope()
	if err := writeJSONFile(key.answerPath(firstDir), &gapAnswer{At: now.Add(-time.Minute), Run: run, Note: "Checked waits"}); err != nil {
		t.Fatal(err)
	}
	jobs := []*JobStatus{
		{Job: Job{ID: "1", Created: now.Add(-2 * time.Minute)}, State: JobDone,
			Impatience: &JobImpatience{Nudges: []JobNudge{{Run: &run}}}},
		{Job: Job{ID: "2", Created: now.Add(-40 * time.Second)}, State: JobDone, Finished: now.Add(-30 * time.Second),
			Impatience: &JobImpatience{FloorRuns: []floorRun{run}}},
	}
	if open := activeGaps(jobs); open[key].job != "2" {
		t.Fatalf("missing gap before deleting the baseline: %+v", open)
	}
	gitIn(t, repo, "rm", "cvfile.baseline.json")
	gitIn(t, repo, "commit", "-qm", "remove baseline")
	if open := activeGaps(jobs); open[key].job != "2" {
		t.Fatalf("deleting the baseline lost the recorded gap: %+v", open)
	}
}

func TestCommittedFloorsSurviveWorkingDeletion(t *testing.T) {
	cv := buildCV(t)
	t.Setenv("CV_STATE_HOME", t.TempDir())
	config := t.TempDir()
	t.Setenv("CV_CONFIG_HOME", config)
	writeFile(t, filepath.Join(config, impatienceFileName), "first_look: 50ms\ncheck_every: 50ms\n")
	t3, sent := recordingT3(t)
	repo := t.TempDir()
	gitRepo(t, repo, map[string]string{
		"cvfile":               "!gate:\n    sleep 2\n\n!outer: inner\n    true\n\n!inner:\n    sleep 2\n",
		"cvfile.baseline.json": `{"rules":{"gate":{"floor":"300ms","reason":"local work"},"inner":{"floor":"300ms","reason":"local lookup"}}}`,
	})
	path := filepath.Join(repo, "cvfile.baseline.json")
	writeFile(t, path, `{"rules":{"inner":{"floor":""}}}`)
	gate := startImpatientJob(t, cv, repo, t3, "gate")
	inner := startImpatientJob(t, cv, repo, t3, "outer")
	for _, j := range []impatientJob{gate, inner} {
		if st := j.wait(t, cv); st.State != JobDone {
			t.Fatalf("job %s ended as %s", j.id, st.State)
		}
		onlyNudge(t, nudgesSent(t, sent, j.id), "working floor omitted", "floor of 300ms", "the committed floor applies")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	absent := startImpatientJob(t, cv, repo, t3, "gate")
	if st := absent.wait(t, cv); st.State != JobDone || st.Impatience == nil ||
		st.Impatience.Floor == nil || st.Impatience.Floor.Min != 300*time.Millisecond {
		t.Fatalf("missing working file lost committed floor: %+v", st.Impatience)
	}
}

func TestFailedVolumeMeasurementIsVisible(t *testing.T) {
	cv := buildCV(t)
	t.Setenv("CV_STATE_HOME", t.TempDir())
	t.Setenv("CV_CONFIG_HOME", t.TempDir())
	t3, _ := recordingT3(t)
	t.Setenv("T3CODE_CLI_PATH", t3)
	repo := t.TempDir()
	gitRepo(t, repo, map[string]string{
		"cvfile":               "!gate:\n    true\n",
		"cvfile.baseline.json": `{"rules":{"gate":{"volume":{"measure":"test","command":"false"}}}}`,
	})
	writeFile(t, filepath.Join(repo, "cvfile.baseline.json"), `{"rules":{"gate":{"volume":{"measure":"test","command":"echo 100000"}}}}`)
	job := startImpatientJob(t, cv, repo, "", "gate")
	st := job.wait(t, cv)
	if st.State != JobDone || st.Impatience == nil || st.Impatience.Volume != 0 || st.Impatience.VolumeError == "" {
		t.Fatalf("job did not report its committed counter failure: %+v", st.Impatience)
	}
	cs := mcpSession(t)
	var detail jobOutput
	callTool(t, cs, "cv_job", map[string]any{"id": job.id}, &detail)
	if detail.Job.VolumeError != st.Impatience.VolumeError || !strings.Contains(strings.Join(detail.Log.Lines, "\n"), "could not measure test volume") {
		t.Fatalf("counter failure missing from MCP details: %+v", detail)
	}
}

func TestEndedJobWasteAndCPUExcludeTheQueue(t *testing.T) {
	cv := buildCV(t)
	t.Setenv("CV_STATE_HOME", t.TempDir())
	config := t.TempDir()
	t.Setenv("CV_CONFIG_HOME", config)
	writeFile(t, filepath.Join(config, impatienceFileName), "first_look: 50ms\ncheck_every: 50ms\n")
	repo := t.TempDir()
	const pool = "queue-test"
	gitRepo(t, repo, map[string]string{
		"cvfile":               "!gate [pool: " + pool + "]:\n    sleep 1\n",
		"cvfile.baseline.json": `{"rules":{"gate":{"floor":"1s","reason":"one local second"}}}`,
	})
	l, err := OpenLedger("")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	held, err := l.Acquire(&AcquireArgs{LeaseRequest: LeaseRequest{Pool: pool, Owner: "test"}, Size: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if held != nil {
			held.Release()
		}
	}()
	job := startImpatientJob(t, cv, repo, "", "gate")
	const delay = 1200 * time.Millisecond
	deadline := time.Now().Add(testWaitLimit)
	for {
		q := l.queuedFor([]string{job.id}, time.Now())[job.id]
		if q >= delay {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("job %s never accumulated %s of queue time", job.id, delay)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := held.Release(); err != nil {
		t.Fatal(err)
	}
	held = nil
	st := job.wait(t, cv)
	q := l.queuedFor([]string{job.id}, st.Finished)[job.id]
	wall := st.Finished.Sub(st.Created)
	if st.State != JobDone || q < delay || st.Impatience == nil || st.Impatience.Use == nil {
		t.Fatalf("missing final job timing (queue %s): %+v", q, st)
	}
	mcp := toMCPJob(st, "")
	if mcp.Use.Wall < time.Second || wall-mcp.Use.Wall < delay ||
		mcp.WasteRatio != float64(mcp.Use.Wall)/float64(time.Second) {
		t.Fatalf("waste %.3f and CPU wall %s should exclude %s queued from %s total", mcp.WasteRatio, mcp.Use.Wall, q, wall)
	}
	st.Impatience.Elapsed = nil // existing job records have ledger waits but no saved elapsed time
	if legacy := JobWasteRatio(st); legacy != float64(wall-q)/float64(time.Second) {
		t.Fatalf("legacy waste %.3f includes queue time from %s total", legacy, wall)
	}
}

func TestMultiGoalWasteNudgeCanBeAnswered(t *testing.T) {
	cv := buildCV(t)
	t.Setenv("CV_STATE_HOME", t.TempDir())
	config := t.TempDir()
	t.Setenv("CV_CONFIG_HOME", config)
	writeFile(t, filepath.Join(config, impatienceFileName), "first_look: 50ms\ncheck_every: 50ms\n")
	t3, sent := recordingT3(t)
	t.Setenv("T3CODE_CLI_PATH", t3)
	repo := t.TempDir()
	gitRepo(t, repo, map[string]string{
		"cvfile":               "!a:\n    sleep 0.6\n\n!b:\n    sleep 0.6\n",
		"cvfile.baseline.json": `{"rules":{"a":{"floor":"100ms","reason":"first step"},"b":{"floor":"100ms","reason":"second step"}}}`,
	})
	command := func(args ...string) {
		t.Helper()
		cmd := exec.Command(cv, args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("cv %v: %v\n%s", args, err, out)
		}
	}
	first := startImpatientJob(t, cv, repo, t3, "a", "b")
	if st := first.wait(t, cv); st.State != JobDone {
		t.Fatalf("first job ended as %s", st.State)
	}
	onlyNudge(t, nudgesSent(t, sent, first.id), "combined floor", "floor of 200ms", "cv -no-cause "+first.id)
	command("-no-cause", first.id, "-note", "Checked both steps")
	second := startImpatientJob(t, cv, repo, t3, "a", "b")
	if st := second.wait(t, cv); st.State != JobDone {
		t.Fatalf("second job ended as %s", st.State)
	}
	cs := mcpSession(t)
	var out jobsOutput
	callTool(t, cs, "cv_jobs", map[string]any{"attention": true}, &out)
	if len(out.Jobs) != 1 || out.Jobs[0].ID != second.id || len(out.Jobs[0].Gaps) != 1 {
		t.Fatalf("combined floor missing from attention: %+v", out)
	}
	gap := out.Jobs[0].Gaps[0]
	if !gap.Aggregate || gap.Rule != "a, b" || gap.Floor != "200ms" || gap.AnsweredJob != first.id {
		t.Fatalf("wrong combined gap: %+v", gap)
	}
	command("-baseline", "-accept-gap", gap.Rule, "-reason", "Accepted both steps")
	gitIn(t, repo, "commit", "-qam", "Accept the combined time")
	command("-baseline-check")
	callTool(t, cs, "cv_jobs", map[string]any{"attention": true}, &out)
	if len(out.Jobs) != 0 {
		t.Fatalf("committed acceptance did not clear combined gap: %+v", out)
	}
}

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
	// Closed when the job's own process has exited. It sends its notices
	// after its end is visible, into directories the test will remove.
	exited chan struct{}
}

func startImpatientJob(t *testing.T, cv, dir, t3 string, args ...string) impatientJob {
	t.Helper()
	var notify *NotifySpec
	if t3 != "" {
		notify = &NotifySpec{Kind: NotifyT3, Target: "thread-worker", CLIPath: t3}
	}
	env := append(os.Environ(), "T3CODE_THREAD_ID=thread-worker")
	job, cmd, _, err := startJobProcess(&StartJobArgs{Exe: cv, Dir: dir, Args: args, Env: env, Notify: notify, Submission: NewSubmissionKey()})
	if err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() {
		if cmd != nil {
			cmd.Wait()
		}
		close(exited)
	}()
	return impatientJob{job.ID, dir, exited}
}

func (j impatientJob) wait(t *testing.T, cv string) *JobStatus {
	t.Helper()
	st, err := WaitJob(cv, j.id)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-j.exited:
	case <-time.After(testWaitLimit):
		t.Fatalf("job %s ended but its process has not exited", j.id)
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

// 🎯T43: real detached jobs, judged by their own cv against committed
// floors, nudge their thread once each, and say why. An agent that raises
// its floor without committing it is still measured against the old one.
func TestASlowJobNudgesItsThreadOnceAgainstItsFloor(t *testing.T) {
	if testing.Short() {
		t.Skip("starts real jobs that run for several seconds")
	}
	cv := buildCV(t)
	t.Setenv("CV_STATE_HOME", t.TempDir())
	config := t.TempDir()
	t.Setenv("CV_CONFIG_HOME", config)
	if err := os.WriteFile(filepath.Join(config, impatienceFileName), []byte(
		"first_look: 1s\ncheck_every: 100ms\nwaste_ratio: 3\nno_floor_after: 2s\nloop_iteration: 1s\nloop_window: 1h\nmin_history: 3\nrechallenge_runs: 4\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t3, sent := recordingT3(t)

	repo := t.TempDir()
	baseline := `{"rules": {
  "gate": {"floor": "1s", "reason": "a probe that should be instant"},
  "padded": {"floor": "1s", "reason": "a probe that should be instant"},
  "inner": {"floor": "1s", "reason": "a lookup that should be instant"},
  "all": {"floor": "1m", "reason": "the whole check"},
  "turn": {"floor": "2s", "reason": "a stand-in for a slow gate"},
  "generous": {"floor": "5s", "reason": "padded on purpose"}
}}`
	gitRepo(t, repo, map[string]string{
		"cvfile": "!gate:\n    sleep 6\n\n!padded:\n    sleep 6\n\n!inner:\n    sleep 6\n\n!all: inner\n    true\n\n" +
			"!turn:\n    sleep 2.5\n\n!generous:\n    sleep 2\n",
		"cvfile.baseline.json": baseline,
	})
	// The agent raises one floor to quiet the nudge, without committing.
	raised := strings.Replace(baseline,
		`"padded": {"floor": "1s", "reason": "a probe that should be instant"}`, `"padded": {"floor": "1m", "reason": "it always takes this long"}`, 1)
	raised = strings.Replace(raised, `"inner": {"floor": "1s"`, `"inner": {"floor": "1m"`, 1)
	writeFile(t, filepath.Join(repo, "cvfile.baseline.json"), raised)

	waste := startImpatientJob(t, cv, repo, t3, "gate")
	padded := startImpatientJob(t, cv, repo, t3, "padded")
	step := startImpatientJob(t, cv, repo, t3, "all")
	commandDir := t.TempDir()
	command := startImpatientJob(t, cv, commandDir, t3, "--", "sleep", "6")
	unheard := startImpatientJob(t, cv, t.TempDir(), "", "--", "sleep", "8")

	for {
		st, err := JobStatusOf(unheard.id)
		if err != nil {
			t.Fatal(err)
		}
		if st.Impatience != nil && st.Impatience.Undelivered() {
			if st.State != JobRunning || !toMCPJob(st, "").NeedsAttention {
				t.Fatalf("unheard job: state %s, needs attention %v; want a running job needing attention", st.State, toMCPJob(st, "").NeedsAttention)
			}
			break
		}
		if st.State != JobRunning {
			t.Fatalf("unheard job %s: no undelivered nudge recorded while it ran (impatience %+v)", st.State, st.Impatience)
		}
		time.Sleep(100 * time.Millisecond)
	}

	for _, j := range []impatientJob{waste, padded, step, command, unheard} {
		if st := j.wait(t, cv); st.State != JobDone {
			t.Fatalf("job %s ended %s; a nudge must not stop or fail a job", j.id, st.State)
		}
	}
	onlyNudge(t, nudgesSent(t, sent, waste.id), "waste", "`cv gate` in", "× its floor of 1s (on `gate`: \"a probe that should be instant\")",
		"So far it has kept 0.0 of", "points at waiting or serial work", "Find where the time goes before running it again", "fake clock", "their own customer id, tenant or database")
	onlyNudge(t, nudgesSent(t, sent, padded.id), "uncommitted raise", "its floor of 1s", "the working baseline raises it to 1m, which counts once committed")
	onlyNudge(t, nudgesSent(t, sent, step.id), "step", "`cv all` in", "step `inner`", "\"a lookup that should be instant\"",
		"the working baseline raises it to 1m, which counts once committed")
	onlyNudge(t, nudgesSent(t, sent, command.id), "no floor", "`sleep 6` in", "no floor to measure it against", "a command has no floor",
		"What is the least this work needs", "<cvfile>.baseline.json", "A floor is not a forecast")
	if msgs := nudgesSent(t, sent, unheard.id); len(msgs) != 0 {
		t.Fatalf("a job with no thread sent %q", msgs)
	}
	st, err := JobStatusOf(waste.id)
	if err != nil {
		t.Fatal(err)
	}
	if ji := st.Impatience; ji == nil || ji.Floor == nil || ji.Floor.Min != time.Second || len(ji.Nudges) != 1 || !ji.Nudges[0].Delivered || ji.Nudges[0].Thread != "thread-worker" {
		t.Fatalf("waste job's record: %+v", st.Impatience)
	}
	if r := toMCPJob(st, "").WasteRatio; r < 5 {
		t.Fatalf("waste ratio %v; want the six-second run over a one-second floor", r)
	}
	if head := gitIn(t, repo, "rev-parse", "HEAD"); st.Impatience.Commit != head {
		t.Fatalf("the job recorded commit %q; its directory was at %s", st.Impatience.Commit, head)
	}
	if u := st.Impatience.Use; u == nil || u.Wall < 5*time.Second || u.Cores < 1 || u.Busy() > 0.25 {
		t.Fatalf("the sleeping job's recorded use: %+v; want its wall time and almost no CPU", u)
	}

	// The missing floor is asked about once per command, not every run.
	again := startImpatientJob(t, cv, commandDir, t3, "--", "sleep", "6")
	again.wait(t, cv)
	if msgs := nudgesSent(t, sent, again.id); len(msgs) != 0 {
		t.Fatalf("the missing floor was asked about again: %q", msgs)
	}

	// A floor an earlier run beat is not a floor.
	for i := 0; i < 2; i++ {
		j := startImpatientJob(t, cv, repo, t3, "generous")
		j.wait(t, cv)
		msgs := nudgesSent(t, sent, j.id)
		if i == 0 && len(msgs) != 0 {
			t.Fatalf("first run of a padded floor nudged: %q", msgs)
		}
		if i == 1 {
			onlyNudge(t, msgs, "floor beaten", "its floor of 5s", "A floor a run beats is not a floor")
		}
	}

	// The third long run of one command is a loop; the fourth, in the same
	// burst, says nothing more about it, but its floor has now stood for
	// rechallenge_runs runs with no measurement proving it.
	var loops []impatientJob
	for i := 0; i < 4; i++ {
		j := startImpatientJob(t, cv, repo, t3, "turn")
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
				"× its floor of 2s", "run the full gate once, at the end")
		case 3:
			onlyNudge(t, msgs, "floor re-challenged", "has stood for 4 runs", "I think it can come down", "cores busy")
		default:
			if len(msgs) != 0 {
				t.Fatalf("loop run %d nudged: %q", i+1, msgs)
			}
		}
	}

	// Each job's own end-of-job notice is sent after its end is visible.
	// Wait for the notices, but fail with a count if a delivery never
	// arrives, instead of hanging the whole suite until its timeout.
	deadline := time.Now().Add(notifyClaimTTL)
	for {
		files, _ := filepath.Glob(filepath.Join(sent, "msg.*"))
		n := 0
		for _, f := range files {
			if data, err := os.ReadFile(f); err == nil && strings.Contains(string(data), "\ncv job ") {
				n++
			}
		}
		if n == 11 {
			break
		}
		if n > 11 || time.Now().After(deadline) {
			t.Fatalf("recorded %d end-of-job notices, want 11", n)
		}
		time.Sleep(100 * time.Millisecond)
	}
}
