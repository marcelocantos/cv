// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

// Admission of detached jobs against the machine's core budget (🎯T32),
// through the built binary: what a queued job shows, and to whom.

package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/marcelocantos/cv"
)

// A loaded machine starts a process slowly; these tests wait this long
// for a job to reach a state.
const admissionPatience = 60 * time.Second

// submit starts `cv -d args...` in a directory of its own and returns the
// job's id. Each job has its own directory so that none has another's
// history to go on.
func (m *machine) submit(args ...string) string {
	m.t.Helper()
	return m.submitIn(m.t.TempDir(), nil, args...)
}

func (m *machine) submitIn(dir string, env []string, args ...string) string {
	m.t.Helper()
	cmd := m.cv(dir, append([]string{"-d"}, args...)...)
	cmd.Env = append(cmd.Env, env...)
	out, err := cmd.Output()
	if err != nil {
		m.t.Fatalf("cv -d %s: %v", strings.Join(args, " "), err)
	}
	id := strings.TrimSpace(string(out))
	m.t.Cleanup(func() { m.cv(m.root, "-cancel", id).Run() })
	return id
}

// job returns what cv -status -json ID says of a job.
func (m *machine) job(id string) *cv.JobStatus {
	m.t.Helper()
	out, err := m.cv(m.root, "-status", "-json", id).Output()
	if err != nil {
		m.t.Fatalf("cv -status -json %s: %v", id, err)
	}
	var jobs []*cv.JobStatus
	if err := json.Unmarshal(out, &jobs); err != nil || len(jobs) != 1 {
		m.t.Fatalf("cv -status -json %s: %v\n%s", id, err, out)
	}
	return jobs[0]
}

func (m *machine) waitState(id string, want cv.JobState) *cv.JobStatus {
	m.t.Helper()
	var st *cv.JobStatus
	waitForWithin(m.t, admissionPatience, fmt.Sprintf("job %s to be %s", id, want), func() bool {
		st = m.job(id)
		return st.State == want
	})
	return st
}

// holdUntilGo is a command that says it has started and then runs until
// the test touches the shared file "go".
func (m *machine) holdUntilGo(started string) []string {
	return []string{"--", "sh", "-c", fmt.Sprintf("touch %s; while [ ! -e %s ]; do sleep 0.05; done", m.shared(started), m.shared("go"))}
}

func (m *machine) output(args ...string) string {
	m.t.Helper()
	out, err := m.cv(m.root, args...).CombinedOutput()
	if err != nil {
		m.t.Fatalf("cv %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return string(out)
}

// A burst of jobs with no pool and no needs: no more run together than
// the budget allows, the rest are queued and say why, and every one
// finishes with its own status.
func TestABurstOfJobsNeverRunsMoreThanTheBudgetAllows(t *testing.T) {
	m := newMachine(t)
	m.admission("cores: 4\ndefault_cores: 2\nunknown_jobs: 100\n")
	const jobs, atOnce = 8, 2
	events := m.shared("events")
	script := fmt.Sprintf("echo start >> %s; while [ ! -e %s ]; do sleep 0.05; done; sleep 0.2; echo end >> %s", events, m.shared("go"), events)
	var ids []string
	for range jobs {
		ids = append(ids, m.submit("--", "sh", "-c", script))
	}

	// Two start; the rest wait, and stay waiting while those run.
	states := func() (running int, queued []*cv.JobStatus) {
		for _, id := range ids {
			switch st := m.job(id); st.State {
			case cv.JobRunning:
				running++
			case cv.JobQueued:
				queued = append(queued, st)
			}
		}
		return running, queued
	}
	waitForWithin(t, admissionPatience, "two jobs running and six queued", func() bool {
		running, queued := states()
		return running == atOnce && len(queued) == jobs-atOnce && len(m.lines("events")) == atOnce
	})
	time.Sleep(3 * time.Second) // several visits by every queued job
	if started := len(m.lines("events")); started != atOnce {
		t.Fatalf("%d jobs have started while the budget is full, want %d", started, atOnce)
	}
	_, queued := states()
	for _, st := range queued {
		if st.Admission == nil || !strings.HasPrefix(st.Admission.Reason, "waiting for 2 cores; 4 of 4 in use by jobs ") {
			t.Fatalf("queued job %s gives the reason %+v", st.ID, st.Admission)
		}
	}

	m.touch("go")
	for _, id := range ids {
		cmd := m.cv(m.root, "-wait", id)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("cv -wait %s: %v\n%s", id, err, out)
		}
	}
	running, peak, starts := 0, 0, 0
	for _, e := range m.lines("events") {
		if e == "start" {
			starts++
			running++
			peak = max(peak, running)
		} else {
			running--
		}
	}
	if starts != jobs || running != 0 {
		t.Fatalf("%d jobs started and %d never ended, want %d and 0", starts, running, jobs)
	}
	if peak != atOnce {
		t.Fatalf("at most %d jobs ran together; the budget allows exactly %d", peak, atOnce)
	}
}

// A queued job says so, and why, wherever an agent looks: the job list,
// cv -status ID, its log, cv -wait and cv -d -wait. Waiting on it waits,
// and ends with the job's own status.
func TestAQueuedJobSaysWhyAndWaitingForItGivesItsOwnStatus(t *testing.T) {
	m := newMachine(t)
	m.admission("cores: 1\ndefault_cores: 1\n")
	first := m.submit(m.holdUntilGo("first-started")...)
	waitForWithin(t, admissionPatience, "the first job to start", func() bool { return m.exists("first-started") })

	second := m.submit("--", "sh", "-c", "touch "+m.shared("second-ran")+"; exit 7")
	st := m.waitState(second, cv.JobQueued)
	why := "waiting for 1 core; 1 of 1 in use by job " + first
	if st.Admission == nil || !st.Admission.Queued || st.Admission.Reason != why || st.Admission.Source != cv.EstimateDefault {
		t.Fatalf("cv -status -json: admission = %+v, want queued with %q on the default", st.Admission, why)
	}
	if list := m.output("-status"); !strings.Contains(list, "job "+second+" queued: "+why+"\n") {
		t.Errorf("cv -status does not give the queued job's reason:\n%s", list)
	}
	detail := m.output("-status", second)
	if !strings.Contains(detail, "job "+second+": queued: "+why+"\n") || !strings.Contains(detail, "estimate: 1 core (default: no earlier run to go on)") {
		t.Errorf("cv -status %s lacks the state, reason or estimate:\n%s", second, detail)
	}
	if log := m.output("-log", second); !strings.Contains(log, "cv: job "+second+" queued: "+why+"\n") {
		t.Errorf("the queued job's log does not say why it waits:\n%s", log)
	}

	// cv -wait says why and keeps waiting.
	var waitErr strings.Builder
	wait := m.cv(m.root, "-wait", second)
	wait.Stderr = &waitErr
	if err := wait.Start(); err != nil {
		t.Fatal(err)
	}
	waited := make(chan error, 1)
	go func() { waited <- wait.Wait() }()

	// So does cv -d -wait, for a job of its own.
	var bothErr strings.Builder
	both := m.cv(t.TempDir(), "-d", "-wait", "--", "sh", "-c", "exit 5")
	both.Stderr = &bothErr
	if err := both.Start(); err != nil {
		t.Fatal(err)
	}
	bothDone := make(chan error, 1)
	go func() { bothDone <- both.Wait() }()

	select {
	case err := <-waited:
		t.Fatalf("cv -wait on a queued job returned (%v) while the job was queued:\n%s", err, waitErr.String())
	case err := <-bothDone:
		t.Fatalf("cv -d -wait returned (%v) while its job was queued:\n%s", err, bothErr.String())
	case <-time.After(5 * time.Second):
	}
	if m.exists("second-ran") {
		t.Fatal("the queued job's command ran while the budget was full")
	}

	m.touch("go")
	if err := <-waited; wait.ProcessState == nil || wait.ProcessState.ExitCode() != 7 {
		t.Fatalf("cv -wait: %v, exit %v; want the job's own status 7\n%s", err, wait.ProcessState, waitErr.String())
	}
	if got := waitErr.String(); !strings.Contains(got, "cv: job "+second+" queued: "+why+"\n") || !strings.Contains(got, "cv: job "+second+" failed\n") {
		t.Errorf("cv -wait said:\n%s\nwant the reason it was queued, then that it failed", got)
	}
	if err := <-bothDone; both.ProcessState == nil || both.ProcessState.ExitCode() != 5 {
		t.Fatalf("cv -d -wait: %v, exit %v; want the job's own status 5\n%s", err, both.ProcessState, bothErr.String())
	}
	if got := bothErr.String(); !strings.Contains(got, " queued: waiting for 1 core") {
		t.Errorf("cv -d -wait said:\n%s\nwant the reason its job was queued", got)
	}
	if !m.exists("second-ran") {
		t.Fatal("the queued job never ran")
	}
	if log := m.output("-log", second); !strings.Contains(log, "cv: job "+second+" admitted after ") {
		t.Errorf("the job's log does not say when it was admitted:\n%s", log)
	}
}

// After a target has run once, its next run, from another worktree of the
// same repository, is admitted on what the first run was measured to cost,
// and cv -status says where the estimate came from.
func TestTheNextRunFromAnotherWorktreeIsAdmittedOnWhatTheFirstCost(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	m := newMachine(t)
	const defaultCores = 7
	m.admission(fmt.Sprintf("cores: 8\ndefault_cores: %d\n", defaultCores))
	repo := filepath.Join(m.root, "repo")
	tree := filepath.Join(m.root, "tree")
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	// A recipe that uses a core for a moment.
	cvfile := "!spin:\n    i=0; while [ $$i -lt 150000 ]; do i=$$((i+1)); done\n"
	if err := os.WriteFile(filepath.Join(repo, "cvfile"), []byte(cvfile), 0o644); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo, "-c", "user.name=test", "-c", "user.email=test@example.invalid"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("init", "-q")
	git("add", "cvfile")
	git("commit", "-q", "-m", "one")
	git("worktree", "add", "-q", tree)

	run := func(dir string) *cv.JobStatus {
		t.Helper()
		id := m.submitIn(dir, nil, "spin")
		if out, err := m.cv(m.root, "-wait", id).CombinedOutput(); err != nil {
			t.Fatalf("cv -wait %s: %v\n%s", id, err, out)
		}
		return m.job(id)
	}
	first := run(repo)
	if a := first.Admission; a == nil || a.Source != cv.EstimateDefault || a.Cores != defaultCores {
		t.Fatalf("the first run was admitted on %+v, want the default of %d cores", a, defaultCores)
	}
	second := run(tree)
	a := second.Admission
	if a == nil || a.Source != cv.EstimateHistory || a.Basis != "highest of 1 run of this command" {
		t.Fatalf("the run from the other worktree was admitted on %+v, want the first run's measured cost", a)
	}
	// One shell loop is at most about a core, and something.
	if a.Cores <= 0 || a.Cores > 2 {
		t.Fatalf("the measured cost is %g cores, want more than none and no more than 2", a.Cores)
	}
	if detail := m.output("-status", second.ID); !strings.Contains(detail, "(history: highest of 1 run of this command)") {
		t.Errorf("cv -status %s does not say where the estimate came from:\n%s", second.ID, detail)
	}
}

// A job with no history is admitted on the default, and no more than two
// such jobs run at once however much of the budget is free.
func TestNoMoreThanTwoJobsWithNoHistoryRunAtOnce(t *testing.T) {
	m := newMachine(t)
	m.admission("cores: 100\n")
	a := m.submit(m.holdUntilGo("a")...)
	b := m.submit(m.holdUntilGo("b")...)
	waitForWithin(t, admissionPatience, "two jobs to start", func() bool { return m.exists("a") && m.exists("b") })
	for _, id := range []string{a, b} {
		if adm := m.job(id).Admission; adm == nil || adm.Source != cv.EstimateDefault || adm.Cores != 4 {
			t.Fatalf("job %s was admitted on %+v, want the default of 4 cores", id, adm)
		}
	}
	c := m.submit(m.holdUntilGo("c")...)
	st := m.waitState(c, cv.JobQueued)
	if !strings.Contains(st.Admission.Reason, "no history") {
		t.Fatalf("the third job waits with %q, want it to say it has no history", st.Admission.Reason)
	}
	time.Sleep(2 * time.Second)
	if m.exists("c") {
		t.Fatal("a third job with no history started while two were running")
	}
	m.touch("go")
	for _, id := range []string{a, b, c} {
		if out, err := m.cv(m.root, "-wait", id).CombinedOutput(); err != nil {
			t.Fatalf("cv -wait %s: %v\n%s", id, err, out)
		}
	}
	if !m.exists("c") {
		t.Fatal("the third job never ran")
	}
}

// A job started from inside a running job (cv -d -wait in a recipe) does
// not queue behind its parent, which holds the budget and is waiting for
// it.
func TestAJobStartedInsideAJobDoesNotQueueBehindIt(t *testing.T) {
	m := newMachine(t)
	m.admission("cores: 1\ndefault_cores: 1\n")
	parent := m.submitIn(t.TempDir(), []string{"CVBIN=" + cvBin},
		"--", "sh", "-c", `"$CVBIN" -d -wait -- touch `+m.shared("child-ran"))
	wait := m.cv(m.root, "-wait", parent)
	done := make(chan error, 1)
	if err := wait.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { done <- wait.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("the parent job failed: %v\n%s", err, m.output("-log", parent))
		}
	case <-time.After(admissionPatience):
		t.Fatalf("parent and child are waiting on each other:\n%s", m.output("-status"))
	}
	if !m.exists("child-ran") {
		t.Fatal("the child job did not run")
	}
	child := m.job("2")
	if child.Origin == nil || child.Origin.ParentJob != parent || child.Admission == nil || !strings.Contains(child.Admission.Basis, "charged to job "+parent+"'s reservation") {
		t.Fatalf("the child job: origin %+v, admission %+v; want it admitted on its parent's reservation", child.Origin, child.Admission)
	}
}

// With no loadmon answering, a job is admitted on the budget alone, and
// says so once.
func TestWithoutLoadmonAJobIsAdmittedOnTheBudgetAndSaysSoOnce(t *testing.T) {
	m := newMachine(t)
	m.admission("cores: 1\ndefault_cores: 1\n")
	first := m.submit(m.holdUntilGo("first-started")...)
	waitForWithin(t, admissionPatience, "the first job to start", func() bool { return m.exists("first-started") })
	second := m.submit("--", "true")
	m.waitState(second, cv.JobQueued)
	time.Sleep(7 * time.Second) // more than one reading of loadmon
	m.touch("go")
	for _, id := range []string{first, second} {
		if out, err := m.cv(m.root, "-wait", id).CombinedOutput(); err != nil {
			t.Fatalf("cv -wait %s: %v\n%s", id, err, out)
		}
		log := m.output("-log", id)
		if n := strings.Count(log, "cv: loadmon unavailable at "); n != 1 {
			t.Errorf("job %s's log says loadmon is unavailable %d times, want once:\n%s", id, n, log)
		}
		if !strings.Contains(log, "admitting job "+id+" on the core budget alone") {
			t.Errorf("job %s's log does not say it was admitted on the budget alone:\n%s", id, log)
		}
	}
}

// While loadmon says the machine's memory is critical, no job starts,
// whatever the budget; the job says why and starts when it eases.
func TestWhileLoadmonSaysCriticalNoJobStarts(t *testing.T) {
	var mu sync.Mutex
	memory := "critical"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		state := memory
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"level":"critical","cpu":{"percent":10,"state":"ok"},"memory":{"percent":97,"state":%q},"disk":{"free_bytes":100000000000,"state":"critical"}}`, state)
	}))
	defer srv.Close()

	m := newMachine(t)
	id := m.submitIn(t.TempDir(), []string{"CV_LOADMON_URL=" + srv.URL}, "--", "touch", m.shared("ran"))
	st := m.waitState(id, cv.JobQueued)
	if want := "waiting: loadmon reports memory pressure as critical"; st.Admission.Reason != want {
		t.Fatalf("reason = %q, want %q", st.Admission.Reason, want)
	}
	if m.exists("ran") {
		t.Fatal("the job ran while loadmon said critical")
	}
	// A disk in its critical state alone holds nothing back.
	mu.Lock()
	memory = "ok"
	mu.Unlock()
	if out, err := m.cv(m.root, "-wait", id).CombinedOutput(); err != nil {
		t.Fatalf("cv -wait %s: %v\n%s", id, err, out)
	}
	if !m.exists("ran") {
		t.Fatal("the job did not run once memory eased")
	}
}

// An explicit declaration, -needs on a command or [needs:] on a rule,
// overrides what cv measured.
func TestADeclarationOverridesTheMeasuredCost(t *testing.T) {
	m := newMachine(t)
	m.admission("cores: 8\n")
	dir := m.project(`
!light:
    true

!heavy [needs: cpu=3]: light
    true
`)
	estimate := func(args ...string) *cv.JobAdmission {
		t.Helper()
		id := m.submitIn(dir, nil, args...)
		if out, err := m.cv(m.root, "-wait", id).CombinedOutput(); err != nil {
			t.Fatalf("cv -wait %s: %v\n%s", id, err, out)
		}
		a := m.job(id).Admission
		if a == nil {
			t.Fatalf("job %s (%s) has no admission record", id, strings.Join(args, " "))
		}
		return a
	}
	estimate("--", "true")
	if a := estimate("--", "true"); a.Source != cv.EstimateHistory {
		t.Fatalf("a second run of a command: %+v, want its history", a)
	}
	if a := estimate("-needs", "cpu=5", "--", "true"); a.Source != cv.EstimateDeclared || a.Cores != 5 {
		t.Fatalf("the same command with -needs cpu=5: %+v, want 5 cores, declared", a)
	}
	// A rule's declaration counts for the job that runs it, reached as a
	// prerequisite or named.
	estimate("heavy")
	if a := estimate("heavy"); a.Source != cv.EstimateDeclared || a.Cores != 3 {
		t.Fatalf("a target whose rule declares [needs: cpu=3], with history: %+v, want 3 cores, declared", a)
	}
	if a := estimate("light"); a.Source == cv.EstimateDeclared {
		t.Fatalf("a target that reaches no declaring rule: %+v, want no declaration", a)
	}
}

// Cancelling a queued job ends it without its command ever having run,
// and gives up its place in the queue.
func TestCancellingAQueuedJobRunsNothing(t *testing.T) {
	m := newMachine(t)
	m.admission("cores: 1\ndefault_cores: 1\n")
	first := m.submit(m.holdUntilGo("first-started")...)
	waitForWithin(t, admissionPatience, "the first job to start", func() bool { return m.exists("first-started") })
	second := m.submit("--", "touch", m.shared("second-ran"))
	m.waitState(second, cv.JobQueued)
	third := m.submit("--", "touch", m.shared("third-ran"))
	m.waitState(third, cv.JobQueued)
	waitForWithin(t, admissionPatience, "the third job to see one job ahead of it", func() bool {
		return strings.HasSuffix(m.job(third).Admission.Reason, "; 1 job ahead")
	})

	m.output("-cancel", second)
	if st := m.job(second); st.State != cv.JobCancelled {
		t.Fatalf("the cancelled job is %s", st.State)
	}
	waitForWithin(t, admissionPatience, "the third job to be first in the queue", func() bool {
		return !strings.Contains(m.job(third).Admission.Reason, "ahead")
	})
	m.touch("go")
	for _, id := range []string{first, third} {
		if out, err := m.cv(m.root, "-wait", id).CombinedOutput(); err != nil {
			t.Fatalf("cv -wait %s: %v\n%s", id, err, out)
		}
	}
	if m.exists("second-ran") {
		t.Fatal("the cancelled job's command ran")
	}
	if !m.exists("third-ran") {
		t.Fatal("the job queued behind the cancelled one never ran")
	}
}

// Replacing the daemon strands nothing: a job queued through the old
// daemon is still queued when it has gone, starts when there is room, and
// a cv -wait that was on it throughout gets its status.
func TestAQueuedJobSurvivesTheDaemonBeingReplaced(t *testing.T) {
	m := newMachine(t)
	m.admission("cores: 1\ndefault_cores: 1\n")
	daemon1, sock := m.startDaemon()
	viaDaemon := func(args ...string) string {
		t.Helper()
		out, err := m.cvWithSock(t.TempDir(), sock, append([]string{"-d"}, args...)...).Output()
		if err != nil {
			t.Fatalf("cv -d via the daemon: %v", err)
		}
		id := strings.TrimSpace(string(out))
		t.Cleanup(func() { m.cv(m.root, "-cancel", id).Run() })
		return id
	}
	running := viaDaemon(m.holdUntilGo("first-started")...)
	waitForWithin(t, admissionPatience, "the first job to start", func() bool { return m.exists("first-started") })
	queued := viaDaemon("--", "sh", "-c", "touch "+m.shared("second-ran")+"; exit 3")
	m.waitState(queued, cv.JobQueued)

	wait := m.cvWithSock(m.root, sock, "-wait", queued)
	if err := wait.Start(); err != nil {
		t.Fatal(err)
	}
	waited := make(chan error, 1)
	go func() { waited <- wait.Wait() }()
	time.Sleep(300 * time.Millisecond)

	if err := daemon1.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := daemon1.Wait(); err != nil {
		t.Fatalf("the daemon exited with an error on SIGTERM: %v", err)
	}
	if st := m.job(queued); st.State != cv.JobQueued {
		t.Fatalf("with the daemon gone the queued job is %s", st.State)
	}
	if st := m.job(running); st.State != cv.JobRunning {
		t.Fatalf("with the daemon gone the running job is %s", st.State)
	}

	daemon2 := m.cvWithSock(m.root, sock, "-daemon")
	if err := daemon2.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = daemon2.Process.Signal(syscall.SIGTERM)
		_ = daemon2.Wait()
	})
	waitFor(t, "the replacement daemon's socket", func() bool {
		_, err := os.Stat(sock)
		return err == nil
	})
	if st := m.job(queued); st.State != cv.JobQueued || m.exists("second-ran") {
		t.Fatalf("under the replacement daemon the queued job is %s (ran: %v), want still queued", st.State, m.exists("second-ran"))
	}

	m.touch("go")
	select {
	case <-waited:
	case <-time.After(admissionPatience):
		t.Fatal("cv -wait on the queued job never returned")
	}
	if wait.ProcessState == nil || wait.ProcessState.ExitCode() != 3 {
		t.Fatalf("cv -wait exited %v, want the job's own status 3", wait.ProcessState)
	}
	if !m.exists("second-ran") {
		t.Fatal("the queued job never ran")
	}
}

// An agent must not treat a queued job as stuck.
func TestHelpAgentSaysAQueuedJobIsHealthy(t *testing.T) {
	out, err := exec.Command(cvBin, "-help-agent").Output()
	if err != nil {
		t.Fatal(err)
	}
	guide := strings.Join(strings.Fields(string(out)), " ")
	for _, want := range []string{
		"A queued job is healthy",
		"Do not cancel it, submit it again, or wrap it in a shorter timeout",
		"admission.yaml",
	} {
		if !strings.Contains(guide, want) {
			t.Errorf("cv -help-agent does not say %q", want)
		}
	}
}

// Nothing a queued job's cvfile does may happen before the job is
// admitted: expanding $[shell …] runs commands, and a job that has run
// them is not queued. Cancelling it cannot take them back.
func TestNothingOfAQueuedJobsCvfileRunsBeforeItIsAdmitted(t *testing.T) {
	m := newMachine(t)
	m.admission("cores: 1\ndefault_cores: 1\nunknown_jobs: 100\n")
	hold := m.submit(m.holdUntilGo("first-started")...)
	waitForWithin(t, admissionPatience, "the first job to start", func() bool { return m.exists("first-started") })

	dir := m.project("stamp = $[shell echo x >> SHARED/expanded]\n\n!work:\n    echo ran >> SHARED/ran\n")
	queued := m.submitIn(dir, nil, "work")
	m.waitState(queued, cv.JobQueued)
	time.Sleep(2 * time.Second)
	if m.exists("expanded") {
		t.Fatal("the cvfile's $[shell …] ran while its job was queued")
	}
	cancelled := m.submitIn(dir, nil, "work")
	m.waitState(cancelled, cv.JobQueued)
	m.output("-cancel", cancelled)
	time.Sleep(time.Second)
	if m.exists("expanded") {
		t.Fatal("a queued job that was cancelled had already run its cvfile's shell")
	}

	m.touch("go")
	for _, id := range []string{hold, queued} {
		if out, err := m.cv(m.root, "-wait", id).CombinedOutput(); err != nil {
			t.Fatalf("cv -wait %s: %v\n%s", id, err, out)
		}
	}
	if n := len(m.lines("expanded")); n != 1 {
		t.Fatalf("the cvfile's shell ran %d times for the one job that was admitted, want 1", n)
	}
	if n := len(m.lines("ran")); n != 1 {
		t.Fatalf("the recipe ran %d times, want 1", n)
	}
}

// A job that waited sees what the job ahead of it did: a [once] recipe
// that the first job completed is not run again because the second job
// read the build state while it was queued.
func TestAQueuedJobSeesWhatTheJobAheadOfItDid(t *testing.T) {
	m := newMachine(t)
	m.admission("cores: 1\ndefault_cores: 1\nunknown_jobs: 100\n")
	dir := m.project("!release [once]:\n    echo run >> SHARED/runs\n    sleep 1\n")
	first := m.submitIn(dir, nil, "release")
	waitForWithin(t, admissionPatience, "the first job's recipe to start", func() bool { return m.exists("runs") })
	second := m.submitIn(dir, nil, "release")
	m.waitState(second, cv.JobQueued)
	for _, id := range []string{first, second} {
		if out, err := m.cv(m.root, "-wait", id).CombinedOutput(); err != nil {
			t.Fatalf("cv -wait %s: %v\n%s", id, err, out)
		}
	}
	if n := len(m.lines("runs")); n != 1 {
		t.Fatalf("a [once] recipe ran %d times for two submissions, want 1", n)
	}
}

// A job queued for a pool holds no cores while it waits, so a batch job
// cannot reserve the whole budget and then sit on a pool that a
// higher-priority job needs, or that the machine's other work is held up
// behind.
func TestAJobWaitingForAPoolHoldsNoCores(t *testing.T) {
	for name, build := range map[string]func(m *machine) []string{
		"an ad-hoc command": func(m *machine) []string {
			return []string{"-pool", "lab", "--", "touch", m.shared("b-ran")}
		},
		"a cvfile rule": func(m *machine) []string {
			dir := m.project("!b [pool: lab]:\n    touch SHARED/b-ran\n")
			return []string{"@" + dir, "b"}
		},
	} {
		t.Run(name, func(t *testing.T) {
			m := newMachine(t)
			m.pools("lab: 1\n")
			m.admission("cores: 2\ndefault_cores: 1\nunknown_jobs: 100\n")
			holder := m.submit(append([]string{"-pool", "lab"}, m.holdUntilGo("h-started")...)...)
			waitForWithin(t, admissionPatience, "the pool holder to start", func() bool { return m.exists("h-started") })

			args := build(m)
			var batch string
			if strings.HasPrefix(args[0], "@") {
				batch = m.submitIn(strings.TrimPrefix(args[0], "@"), nil, args[1:]...)
			} else {
				batch = m.submit(args...)
			}
			// Let the batch job settle in its wait for the pool.
			time.Sleep(3 * time.Second)
			other := m.submit("--", "touch", m.shared("c-ran"))
			waitForWithin(t, admissionPatience, "an unrelated job to run while the batch job waits for its pool", func() bool { return m.exists("c-ran") })
			if m.exists("b-ran") {
				t.Fatal("the batch job ran although the pool was held")
			}
			m.touch("go")
			for _, id := range []string{holder, batch, other} {
				if out, err := m.cv(m.root, "-wait", id).CombinedOutput(); err != nil {
					t.Fatalf("cv -wait %s: %v\n%s", id, err, out)
				}
			}
			if !m.exists("b-ran") {
				t.Fatal("the batch job never ran once the pool was free")
			}
		})
	}
}

// A job that fans out several jobs of its own and waits for them is
// charged for them: they run inside its reservation, one at a time here
// because the reservation is one core, and the pair cannot deadlock.
func TestAParentsChildrenAreBoundedByItsReservation(t *testing.T) {
	m := newMachine(t)
	m.admission("cores: 2\ndefault_cores: 1\nunknown_jobs: 100\n")
	events := m.shared("events")
	child := fmt.Sprintf("echo s >> %s; sleep 0.6; echo e >> %s", events, events)
	parent := m.submitIn(t.TempDir(), []string{"CVBIN=" + cvBin},
		"--", "sh", "-c", `for i in 1 2 3 4; do "$CVBIN" -d -wait -- sh -c '`+child+`' & done; wait`)
	done := make(chan error, 1)
	wait := m.cv(m.root, "-wait", parent)
	if err := wait.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { done <- wait.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("the parent failed: %v\n%s", err, m.output("-log", parent))
		}
	case <-time.After(admissionPatience):
		t.Fatalf("parent and children deadlocked:\n%s", m.output("-status"))
	}
	running, peak, starts := 0, 0, 0
	for _, e := range m.lines("events") {
		if e == "s" {
			starts++
			running++
			peak = max(peak, running)
		} else {
			running--
		}
	}
	if starts != 4 {
		t.Fatalf("%d children ran, want 4", starts)
	}
	if peak != 1 {
		t.Fatalf("%d children ran together inside a reservation of 1 core, want 1", peak)
	}
}
