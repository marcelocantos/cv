// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// budget is admission settings with a budget of cores and the stock
// default and limit for jobs with no history.
func budget(cores float64) *AdmissionSettings {
	return &AdmissionSettings{Cores: cores, DefaultCores: defaultJobCores, UnknownJobs: unknownJobsAtOnce}
}

// queueJob puts job in the admission queue with an estimate of cores from
// source.
func queueJob(t *testing.T, l *Ledger, job string, cores float64, source string, priority int) int64 {
	t.Helper()
	id, err := l.Enqueue(&LeaseRequest{
		Pool: coresPoolName, Priority: priority, Owner: "job " + job, JobID: job,
		Grant: coreGrant{Cores: cores, Source: source}.text(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// knock is one visit of a queued job.
func knock(t *testing.T, l *Ledger, id int64, s *AdmissionSettings) (Standing, coreGrant) {
	t.Helper()
	standing, grant, err := l.tryAdmitCores(id, s, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	return standing, grant
}

// admitNow queues job and expects it admitted at once.
func admitNow(t *testing.T, l *Ledger, job string, cores float64, source string, s *AdmissionSettings) int64 {
	t.Helper()
	id := queueJob(t, l, job, cores, source, 0)
	if standing, grant := knock(t, l, id, s); standing != StandingHolding {
		t.Fatalf("job %s (%g cores): not admitted: %s", job, cores, grant.Reason)
	}
	return id
}

// mustWait expects a visit to leave the job queued, and returns why.
func mustWait(t *testing.T, l *Ledger, id int64, s *AdmissionSettings) string {
	t.Helper()
	standing, grant := knock(t, l, id, s)
	if standing != StandingWaiting {
		t.Fatalf("lease %d: standing %d, want waiting", id, standing)
	}
	return grant.Reason
}

func TestJobsAreAdmittedUpToTheBudgetAndNoFurther(t *testing.T) {
	l := testLedger(t, newFakeClock())
	s := budget(16)
	var running []int64
	for _, job := range []string{"2301", "2302", "2303", "2305"} {
		cores := 4.0
		if job == "2305" {
			cores = 2
		}
		running = append(running, admitNow(t, l, job, cores, EstimateHistory, s))
	}
	// 14 of 16 are reserved: 6 more do not fit, and the job says who has them.
	waiter := queueJob(t, l, "2310", 6, EstimateHistory, 0)
	if got, want := mustWait(t, l, waiter, s), "waiting for 6 cores; 14 of 16 in use by jobs 2301, 2302, 2303, 2305"; got != want {
		t.Fatalf("reason = %q, want %q", got, want)
	}
	if adm, err := l.JobAdmission("2310"); err != nil || adm == nil || !adm.Queued || adm.Cores != 6 || adm.Source != EstimateHistory {
		t.Fatalf("JobAdmission(2310) = %+v, %v; want queued on 6 cores from history", adm, err)
	}
	// One 4-core job ends: 10 + 6 fit exactly.
	if err := l.End(running[0]); err != nil {
		t.Fatal(err)
	}
	if standing, grant := knock(t, l, waiter, s); standing != StandingHolding || grant.Forced {
		t.Fatalf("after 4 cores were freed: standing %d, grant %+v; want admitted, not forced", standing, grant)
	}
	if adm, _ := l.JobAdmission("2310"); adm == nil || adm.Queued || adm.Reason != "" {
		t.Fatalf("JobAdmission(2310) after admission = %+v, want not queued", adm)
	}
}

func TestNothingPassesTheHeadOfTheQueue(t *testing.T) {
	l := testLedger(t, newFakeClock())
	s := budget(8)
	admitNow(t, l, "1", 6, EstimateHistory, s)
	head := queueJob(t, l, "2", 4, EstimateHistory, 0)
	small := queueJob(t, l, "3", 1, EstimateHistory, 0)
	mustWait(t, l, head, s)
	// One core would fit beside the six, but the head would then wait
	// behind every small job that arrived after it.
	if got := mustWait(t, l, small, s); !strings.HasSuffix(got, "; 1 job ahead") {
		t.Fatalf("the job behind the head waits with %q, want it to say 1 job is ahead", got)
	}
}

func TestAHigherPriorityJobIsAdmittedFirst(t *testing.T) {
	l := testLedger(t, newFakeClock())
	s := budget(4)
	holder := admitNow(t, l, "1", 4, EstimateHistory, s)
	low := queueJob(t, l, "2", 4, EstimateHistory, 0)
	high := queueJob(t, l, "3", 4, EstimateHistory, 5)
	mustWait(t, l, low, s)
	mustWait(t, l, high, s)
	if err := l.End(holder); err != nil {
		t.Fatal(err)
	}
	mustWait(t, l, low, s)
	if standing, _ := knock(t, l, high, s); standing != StandingHolding {
		t.Fatal("the higher-priority job was not admitted when the cores came free")
	}
}

func TestAJobTooBigForTheBudgetRunsAlone(t *testing.T) {
	l := testLedger(t, newFakeClock())
	s := budget(8)
	small := admitNow(t, l, "1", 0.5, EstimateHistory, s)
	big := queueJob(t, l, "2", 20, EstimateDeclared, 0)
	if got, want := mustWait(t, l, big, s), "waiting for 8 cores; 0.5 of 8 in use by job 1"; got != want {
		t.Fatalf("reason = %q, want %q", got, want)
	}
	if err := l.End(small); err != nil {
		t.Fatal(err)
	}
	if standing, grant := knock(t, l, big, s); standing != StandingHolding || grant.Forced {
		t.Fatalf("a job bigger than the budget on an empty machine: standing %d, grant %+v; want admitted", standing, grant)
	}
	// And while it runs, nothing else starts.
	next := queueJob(t, l, "3", 0.1, EstimateHistory, 0)
	mustWait(t, l, next, s)
}

// keepFor moves the clock on by d in steps short enough that the leases
// in keep stay renewed, visiting waiter at each step. It returns the
// waiter's standing at the end.
func keepFor(t *testing.T, l *Ledger, clock *fakeClock, d time.Duration, s *AdmissionSettings, waiter int64, keep ...int64) (Standing, coreGrant) {
	t.Helper()
	const step = 10 * time.Second
	var standing Standing
	var grant coreGrant
	for end := clock.up + d; clock.up < end; {
		clock.up += step
		for _, id := range keep {
			if !renew(t, l, clock, id) {
				t.Fatalf("lease %d lapsed while the test kept it", id)
			}
		}
		if standing, grant = knock(t, l, waiter, s); standing != StandingWaiting {
			return standing, grant
		}
	}
	return standing, grant
}

func TestAStalledQueueAdmitsItsHead(t *testing.T) {
	clock := newFakeClock()
	l := testLedger(t, clock)
	s := budget(8)
	long := admitNow(t, l, "1", 8, EstimateHistory, s)
	head := queueJob(t, l, "2", 4, EstimateHistory, 0)
	behind := queueJob(t, l, "3", 4, EstimateHistory, 0)

	// Just short of the limit it still waits.
	if standing, _ := keepFor(t, l, clock, admissionStallAfter-20*time.Second, s, head, long, behind); standing != StandingWaiting {
		t.Fatal("the head was admitted before the queue had stalled for long enough")
	}
	standing, grant := keepFor(t, l, clock, 30*time.Second, s, head, long, behind)
	if standing != StandingHolding || !grant.Forced {
		t.Fatalf("after %s with no admission: standing %d, grant %+v; want the head admitted, marked forced", admissionStallAfter, standing, grant)
	}
	if adm, _ := l.JobAdmission("2"); adm == nil || !adm.Forced {
		t.Fatalf("JobAdmission(2) = %+v, want it to say the job was forced in", adm)
	}
	// One job per interval: the next waits a full interval of its own,
	// counted from this admission.
	if standing, _ := keepFor(t, l, clock, admissionStallAfter-20*time.Second, s, behind, long, head); standing != StandingWaiting {
		t.Fatal("a second job was forced in before another interval had passed")
	}
}

func TestOnlySoManyJobsWithNoHistoryRunAtOnce(t *testing.T) {
	clock := newFakeClock()
	l := testLedger(t, clock)
	s := budget(64)
	a := admitNow(t, l, "1", 4, EstimateDefault, s)
	b := admitNow(t, l, "2", 4, EstimateDefault, s)
	third := queueJob(t, l, "3", 4, EstimateDefault, 0)
	if got := mustWait(t, l, third, s); !strings.Contains(got, "no history") || !strings.Contains(got, "jobs 1, 2") {
		t.Fatalf("reason = %q, want it to say two jobs with no history are running and name them", got)
	}
	// A job cv has measured is not what the limit is about: it starts,
	// though it queued behind the held one.
	known := queueJob(t, l, "4", 4, EstimateHistory, 0)
	if standing, _ := knock(t, l, known, s); standing != StandingHolding {
		t.Fatal("a job with history waited behind a job held only by the limit on jobs without")
	}
	// The limit holds a job for a while, not for ever.
	if standing, _ := keepFor(t, l, clock, admissionStallAfter+10*time.Second, s, third, a, b, known); standing != StandingHolding {
		t.Fatalf("after %s the job with no history is still held by the limit", admissionStallAfter)
	}
}

func TestARunningJobWithoutAReservationCountsForACore(t *testing.T) {
	l := testLedger(t, newFakeClock())
	s := budget(2)
	// A job a cv from before admission is running: it holds its liveness
	// lease and nothing else.
	old, err := l.ClaimImmediate(&LeaseRequest{Pool: jobPool("77"), Owner: "job 77", JobID: "77"})
	if err != nil {
		t.Fatal(err)
	}
	waiter := queueJob(t, l, "78", 2, EstimateHistory, 0)
	if got, want := mustWait(t, l, waiter, s), "waiting for 2 cores; 1 of 2 in use (1 running job without a reservation counted at 1 core each)"; got != want {
		t.Fatalf("reason = %q, want %q", got, want)
	}
	if err := l.End(old); err != nil {
		t.Fatal(err)
	}
	if standing, _ := knock(t, l, waiter, s); standing != StandingHolding {
		t.Fatal("not admitted once the old job had ended")
	}
	// The waiter's own liveness lease is not counted against it.
	if _, err := l.ClaimImmediate(&LeaseRequest{Pool: jobPool("79"), Owner: "job 79", JobID: "79"}); err != nil {
		t.Fatal(err)
	}
	l.End(waiter)
	admitNow(t, l, "79", 2, EstimateHistory, s)
}

// Forty copies of new work queue before any has been measured. Once the
// first has run, the ones still waiting take its cost in place of the
// default, and are no longer held as jobs with no history.
func TestAQueuedJobTakesAFreshEstimateWhenItsWorkHasBeenMeasured(t *testing.T) {
	l := testLedger(t, newFakeClock())
	s := budget(16)
	admitNow(t, l, "1", 4, EstimateDefault, s)
	admitNow(t, l, "2", 4, EstimateDefault, s)
	third := queueJob(t, l, "3", 4, EstimateDefault, 0)
	if got := mustWait(t, l, third, s); !strings.Contains(got, "no history") {
		t.Fatalf("reason = %q, want the limit on jobs with no history", got)
	}
	measured := coreGrant{Cores: 2.5, Source: EstimateHistory, Basis: "highest of 1 run of this command"}
	standing, grant, err := l.tryAdmitCores(third, s, "", &measured)
	if err != nil {
		t.Fatal(err)
	}
	if standing != StandingHolding || grant.Cores != 2.5 || grant.Source != EstimateHistory {
		t.Fatalf("with a fresh estimate: standing %d, grant %+v; want admitted on 2.5 cores from history", standing, grant)
	}
	if adm, _ := l.JobAdmission("3"); adm == nil || adm.Cores != 2.5 || adm.Source != EstimateHistory {
		t.Fatalf("JobAdmission(3) = %+v, want the fresh estimate", adm)
	}
}

func TestAJobInsideARunningJobIsAdmittedAtOnce(t *testing.T) {
	l := testLedger(t, newFakeClock())
	s := budget(1)
	admitNow(t, l, "1", 1, EstimateHistory, s)
	queued := queueJob(t, l, "2", 1, EstimateHistory, 0)
	mustWait(t, l, queued, s)
	// Job 1's recipe starts job 3 and waits for it. Queued behind job 2,
	// which waits for job 1, it would never start.
	child := queueJob(t, l, "3", 0, EstimateParent, 0)
	if standing, grant := knock(t, l, child, s); standing != StandingHolding || grant.Forced {
		t.Fatalf("a job inside a running job: standing %d, grant %+v; want admitted at once", standing, grant)
	}
}

func TestABrakeHoldsNewJobsUntilItLifts(t *testing.T) {
	l := testLedger(t, newFakeClock())
	s := budget(8)
	id := queueJob(t, l, "1", 1, EstimateHistory, 0)
	standing, grant, err := l.tryAdmitCores(id, s, "loadmon reports memory pressure as critical", nil)
	if err != nil {
		t.Fatal(err)
	}
	if standing != StandingWaiting || grant.Reason != "waiting: loadmon reports memory pressure as critical" {
		t.Fatalf("with the brake on: standing %d, reason %q", standing, grant.Reason)
	}
	if standing, _ := knock(t, l, id, s); standing != StandingHolding {
		t.Fatal("not admitted once the brake lifted")
	}
}

func TestAnEstimateComesFromADeclarationThenHistoryThenTheDefault(t *testing.T) {
	l := testLedger(t, newFakeClock())
	s := budget(16)
	key := jobKey{Repo: "/repo", Command: "gate", Label: "nightly"}
	estimate := func(key jobKey, declared float64) coreGrant {
		t.Helper()
		g, err := l.estimateJob(key, declared, s)
		if err != nil {
			t.Fatal(err)
		}
		return g
	}
	record := func(key jobKey, cpu, run time.Duration) {
		t.Helper()
		if err := l.recordJobCost(&jobCost{JobID: "1", Key: key, Run: run, CPU: cpu}); err != nil {
			t.Fatal(err)
		}
	}

	if g := estimate(key, 0); g.Source != EstimateDefault || g.Cores != defaultJobCores {
		t.Fatalf("with nothing known: %+v, want the default of %g cores", g, defaultJobCores)
	}

	// Another command in the repository has run: its cost is the prior.
	other := jobKey{Repo: "/repo", Command: "lint"}
	record(other, 30*time.Second, 60*time.Second)
	if g := estimate(key, 0); g.Source != EstimateHistory || g.Cores != 0.5 || !strings.Contains(g.Basis, "has not run before") {
		t.Fatalf("with only another command's run: %+v, want 0.5 cores from the repository's history", g)
	}

	// A run with the same label counts before the repository's.
	record(jobKey{Repo: "/repo", Command: "sh /tmp/x1.sh", Label: "nightly"}, 120*time.Second, 60*time.Second)
	if g := estimate(key, 0); g.Cores != 2 || !strings.Contains(g.Basis, "with this label") {
		t.Fatalf("with a run of the same label: %+v, want 2 cores from it", g)
	}

	// The command's own runs count first, and the highest of them: a run
	// starved by a loaded machine measures low.
	record(key, 300*time.Second, 100*time.Second)
	record(key, 100*time.Second, 100*time.Second)
	if g := estimate(key, 0); g.Cores != 3 || g.Basis != "highest of 2 runs of this command" {
		t.Fatalf("with two runs of the command: %+v, want 3 cores, the higher", g)
	}
	// The same command elsewhere is other work.
	if g := estimate(jobKey{Repo: "/elsewhere", Command: "gate"}, 0); g.Source != EstimateDefault {
		t.Fatalf("the same command in another repository: %+v, want the default", g)
	}

	// A declaration overrides what was measured.
	if g := estimate(key, 6); g.Source != EstimateDeclared || g.Cores != 6 {
		t.Fatalf("with a declaration: %+v, want 6 cores, declared", g)
	}

	// No estimate is nothing, and none from history is more than the machine.
	idle := jobKey{Repo: "/idle", Command: "watch"}
	record(idle, time.Second, time.Hour)
	if g := estimate(idle, 0); g.Cores != minJobCores {
		t.Fatalf("a job that only waited: %+v, want the floor of %g", g, minJobCores)
	}
	wide := jobKey{Repo: "/wide", Command: "build"}
	record(wide, 400*time.Second, 10*time.Second)
	if g := estimate(wide, 0); g.Cores != 16 {
		t.Fatalf("a job measured at 40 cores: %+v, want the budget of 16", g)
	}
	// A burst of a few milliseconds is not many cores.
	quick := jobKey{Repo: "/quick", Command: "true"}
	record(quick, 40*time.Millisecond, 10*time.Millisecond)
	if g := estimate(quick, 0); g.Cores != minJobCores {
		t.Fatalf("a job that ran 10 ms: %+v, want the floor", g)
	}
}

// A cv from before admission must still be able to open the ledger after
// this cv has: it may be the process of a job that is running through the
// upgrade. The cost table is therefore added without a new schema version.
func TestTheCostTableIsAddedWithoutANewSchemaVersion(t *testing.T) {
	const versionBeforeAdmission = 9
	if ledgerSchemaVersion != versionBeforeAdmission {
		t.Skipf("the schema has moved on to version %d for another reason", ledgerSchemaVersion)
	}
	path := filepath.Join(t.TempDir(), "ledger.db")
	clock := newFakeClock()
	l, err := openLedger(path, clock)
	if err != nil {
		t.Fatal(err)
	}
	// What a ledger made by the cv before admission looks like.
	if _, err := l.db.Exec(`DROP TABLE job_cost`); err != nil {
		t.Fatal(err)
	}
	l.Close()

	l, err = openLedger(path, clock)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if err := l.recordJobCost(&jobCost{JobID: "1", Key: jobKey{Repo: "/r", Command: "c"}, Run: time.Second, CPU: time.Second}); err != nil {
		t.Fatalf("recording a cost in a ledger made before admission: %v", err)
	}
	var version int
	if err := l.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != versionBeforeAdmission {
		t.Fatalf("user_version = %d, want %d: an older cv refuses a ledger with a version it does not know", version, versionBeforeAdmission)
	}
}

func TestAdmissionSettingsFile(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CV_CONFIG_HOME", dir)
	write := func(content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, admissionFileName), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Remove(filepath.Join(dir, admissionFileName)); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	s, err := LoadAdmissionSettings()
	if err != nil || *s != *defaultAdmissionSettings() {
		t.Fatalf("with no file: %+v, %v; want the defaults", s, err)
	}
	write("cores: 12   # leave four for the editor\n")
	if s, err = LoadAdmissionSettings(); err != nil || s.Cores != 12 || s.DefaultCores != defaultJobCores || s.UnknownJobs != unknownJobsAtOnce {
		t.Fatalf("with cores: 12: %+v, %v", s, err)
	}
	write("cores: 24.5\ndefault_cores: 2\nunknown_jobs: 3\n")
	if s, err = LoadAdmissionSettings(); err != nil || *s != (AdmissionSettings{Cores: 24.5, DefaultCores: 2, UnknownJobs: 3}) {
		t.Fatalf("with all three: %+v, %v", s, err)
	}
	for _, bad := range []string{"cores: 0\n", "cores: many\n", "corse: 16\n", "unknown_jobs: 1.5\n", "cores\n"} {
		write(bad)
		s, err := LoadAdmissionSettings()
		if err == nil || !strings.Contains(err.Error(), admissionFileName+":1") {
			t.Errorf("%q: error %v, want one naming the file and line", bad, err)
		}
		if *s != *defaultAdmissionSettings() {
			t.Errorf("%q: settings %+v, want the defaults beside the error", bad, s)
		}
	}
}

// Every thread works in its own worktree, so a job's history is keyed by
// its repository, not by the directory it ran in.
func TestAJobsKeyIsTheSameInEveryWorktreeOfItsRepository(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	tree := filepath.Join(root, "tree")
	git := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=test", "-c", "user.email=test@example.invalid"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	if err := os.MkdirAll(filepath.Join(repo, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "sub", "cvfile"), []byte("!t:\n    true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(repo, "init", "-q")
	git(repo, "add", ".")
	git(repo, "commit", "-q", "-m", "one")
	git(repo, "worktree", "add", "-q", tree)

	main := jobKeyOf(&Job{Dir: repo, Args: []string{"-C", "sub", "-j", "4", "t", "mode=fast"}, Label: "gate"})
	other := jobKeyOf(&Job{Dir: filepath.Join(tree, "sub"), Args: []string{"t", "mode=fast"}, Label: "gate"})
	if main != other {
		t.Fatalf("the same target from two worktrees has keys\n%+v\n%+v", main, other)
	}
	if !strings.HasSuffix(main.Repo, filepath.Join("repo", "sub")) || main.Command != "t mode=fast" {
		t.Fatalf("key = %+v, want the main repository's sub directory and the target with its variables", main)
	}
	// Another directory of the repository, another cvfile and another
	// command are each other work.
	for _, job := range []*Job{
		{Dir: repo, Args: []string{"t", "mode=fast"}},
		{Dir: filepath.Join(repo, "sub"), Args: []string{"-f", "other.cv", "t", "mode=fast"}},
		{Dir: filepath.Join(repo, "sub"), Args: []string{"--", "make", "t"}},
	} {
		if k := jobKeyOf(job); k.Repo == main.Repo && k.Command == main.Command {
			t.Errorf("job %+v has the key of a different job: %+v", job, k)
		}
	}
	// Outside a repository the directory stands for itself.
	if k := jobKeyOf(&Job{Dir: root, Args: []string{"--", "true"}}); k.Repo != root {
		t.Errorf("outside a repository the key's place is %q, want %q", k.Repo, root)
	}
}

// The MCP view of a queued job: its state, what it waits for, and that
// its one launch is queued, not running.
func TestMCPShowsAQueuedJobAndWhatItWaitsFor(t *testing.T) {
	cv := buildCV(t)
	t.Setenv("CV_STATE_HOME", t.TempDir())
	config := t.TempDir()
	t.Setenv("CV_CONFIG_HOME", config)
	if err := os.WriteFile(filepath.Join(config, admissionFileName), []byte("cores: 1\ndefault_cores: 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	start := func(dir string, args ...string) *Job {
		t.Helper()
		job, cmd, _, err := startJobProcess(&StartJobArgs{Exe: cv, Dir: dir, Args: args, Env: os.Environ(), Submission: NewSubmissionKey()})
		if err != nil {
			t.Fatal(err)
		}
		go cmd.Wait()
		return job
	}
	state := func(id string) JobState {
		st, err := jobStatusOf(id, false)
		if err != nil {
			t.Fatal(err)
		}
		return st.State
	}
	gate := filepath.Join(work, "go")
	holder := start(work, "--", "sh", "-c", "touch started; while [ ! -e go ]; do sleep 0.05; done")
	t.Cleanup(func() { os.WriteFile(gate, nil, 0o644); WaitJob(cv, holder.ID) })
	deadline := time.Now().Add(30 * time.Second)
	for !fileExists(filepath.Join(work, "started")) {
		if time.Now().After(deadline) {
			t.Fatal("the first job never started")
		}
		time.Sleep(20 * time.Millisecond)
	}
	queued := start(t.TempDir(), "--", "true")
	t.Cleanup(func() { WaitJob(cv, queued.ID) })
	for state(queued.ID) != JobQueued {
		if time.Now().After(deadline) {
			t.Fatalf("the second job is %s, never queued", state(queued.ID))
		}
		time.Sleep(20 * time.Millisecond)
	}

	cs := mcpSession(t)
	var list jobsOutput
	callTool(t, cs, "cv_jobs", map[string]any{"states": []string{"queued"}}, &list)
	if len(list.Jobs) != 1 || list.Jobs[0].ID != queued.ID {
		t.Fatalf("cv_jobs states=[queued] = %+v, want job %s alone", list.Jobs, queued.ID)
	}
	j := list.Jobs[0]
	want := "waiting for 1 core; 1 of 1 in use by job " + holder.ID
	if j.State != "queued" || j.Queued == nil || j.Queued.Reason != want || j.NeedsAttention {
		t.Fatalf("cv_jobs shows %+v (queued %+v); want state queued, reason %q, needing no attention", j, j.Queued, want)
	}
	if !strings.HasPrefix(j.Estimate, "1 core (default") {
		t.Fatalf("estimate = %q, want 1 core from the default", j.Estimate)
	}
	var what jobOutput
	callTool(t, cs, "cv_job", map[string]any{"id": queued.ID}, &what)
	if what.Job.State != "queued" || what.Job.Queued == nil || what.Job.Queued.Reason != want ||
		len(what.History) != 1 || what.History[0].Outcome != "queued" {
		t.Fatalf("cv_job = %+v, history %+v; want queued with the reason, its one launch queued", what.Job, what.History)
	}

	if err := os.WriteFile(gate, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	done := make(chan *JobStatus, 1)
	go func() {
		st, _ := WaitJob(cv, queued.ID)
		done <- st
	}()
	select {
	case st := <-done:
		if st == nil || st.State != JobDone {
			t.Fatalf("the queued job ended %+v, want done", st)
		}
	case <-ctx.Done():
		t.Fatal("the queued job did not run once the first had ended")
	}
	var after jobOutput
	callTool(t, cs, "cv_job", map[string]any{"id": queued.ID}, &after)
	if after.Job.State != "done" || after.Job.Queued != nil {
		t.Fatalf("after it ran, cv_job = %+v; want done, no longer queued", after.Job)
	}
}
