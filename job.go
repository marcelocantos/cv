// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

// Detached jobs: a cv run that belongs to no shell or agent session.
//
// There is no daemon. `cv --detach` starts a second cv process in its own
// session and returns; that process is the job. Its files live in one
// directory per job under JobsHome:
//
//	job.json   what to run: directory, arguments, environment
//	pid        the job's process id, which is also its process group
//	log        the job's stdout and stderr
//	result     the exit code, written by the job as it ends
//	cancelled  present once someone has cancelled the job
//
// Liveness is a lease in the machine's SQLite ledger (pool "job:<id>"),
// held and renewed by the job process and released as soon as the job
// finishes or is cancelled. If the job supervisor dies without a chance
// to clean up, its lease lapses after 30 s (or on reboot) and the job
// appears interrupted, ready for `cv --resume`.

package cv

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Job is the stored description of a detached run.
type Job struct {
	Runner   string    `json:"runner,omitempty"`
	ID       string    `json:"id"`
	Dir      string    `json:"dir"`                // working directory the run starts in
	Args     []string  `json:"args"`               // cv arguments, without --detach
	Env      []string  `json:"env"`                // environment captured at --detach
	Created  time.Time `json:"created"`            // when --detach was called
	Attempts int       `json:"attempts"`           // how many times the job has been started
	LeaseID  int64     `json:"lease_id,omitempty"` // ledger lease of the latest attempt
	Token    string    `json:"token,omitempty"`    // UUID identifying the latest attempt's process group
	// Submission is the key of the request that created the job. A job
	// with a key exists only once the ledger says the key is its own; see
	// startJobProcess.
	Submission string `json:"submission,omitempty"`
	// Label is a free-form name for people reading the job list.
	Label string `json:"label,omitempty"`
	// About says what the job is for, in the submitter's words (-about).
	About string `json:"about,omitempty"`
	// Meta is the submitter's key/value metadata (-meta KEY=VALUE).
	Meta map[string]string `json:"meta,omitempty"`
	// Origin is who submitted the job, read from the environment it was
	// submitted from. A job recorded before cv kept it gets it from Env
	// when read.
	Origin *JobOrigin `json:"origin,omitempty"`
	// Guarded says the job was submitted from inside a sandbox, so every
	// attempt runs its commands through the guard shell (guard.go).
	Guarded bool `json:"guarded,omitempty"`
}

// errJobNotClaimed marks a job directory whose submission key the ledger
// gives to another job, or to none yet. Such a job is not shown, waited
// on or resumed: it lost a race to launch the same request, or its
// launcher died before claiming the key.
var errJobNotClaimed = errors.New("job does not own its submission")

// JobState is where a job stands, derived from the ledger and its directory.
type JobState string

const (
	JobRunning     JobState = "running"
	JobDone        JobState = "done"        // exited 0
	JobFailed      JobState = "failed"      // exited non-zero
	JobCancelled   JobState = "cancelled"   // stopped by --cancel
	JobInterrupted JobState = "interrupted" // its lease lapsed without a result
)

// JobStatus is a Job together with its current state and active pool leases.
type JobStatus struct {
	Leg *RunnerLeg `json:"leg,omitempty"`
	Job
	State    JobState        `json:"state"`
	ExitCode int             `json:"exit_code"`          // meaningful for JobDone and JobFailed
	Finished time.Time       `json:"finished,omitempty"` // zero unless the job wrote a result
	Leases   []LeaseSnapshot `json:"leases,omitempty"`   // active user-pool leases held/waited by this job
	Note     string          `json:"note,omitempty"`     // something cv did to the job that its exit code does not say
	// Impatience is the job's expectation and the nudges it sent.
	Impatience *JobImpatience `json:"impatience,omitempty"`
}

var currentJobID string

// CurrentJobID returns this process's detached job id, or "" if not a
// detached job.
func CurrentJobID() string { return currentJobID }

// jobResult is what a job writes as it ends.
type jobResult struct {
	ExitCode int       `json:"exit_code"`
	Finished time.Time `json:"finished"`
}

const (
	jobDirEnv = "CV_JOB_DIR" // set for the job's own process, naming its directory
	// JobIDEnv names the job a process runs in. A job's process sets it
	// for its recipes; it does not mark the job supervisor itself.
	JobIDEnv          = "CV_JOB_ID"
	jobLeaseEnv       = "CV_JOB_LEASE"    // ledger lease id held by the job's process
	jobTokenEnv       = "CV_JOB_TOKEN"    // UUID identifying the job's process group
	jobTokenArgPrefix = "--cv-job-token=" // internal first arg keeping the UUID in the kernel cmdline

	// The job's end-of-job notice, kept beside job.json until its first
	// launch registers it in the ledger. Whoever launches the job, its
	// original launcher or another process finishing a launch that one
	// died in, registers the same notice. Not in job.json, because that
	// is what -status -json prints and the notice may carry a token.
	jobNotifyFile = "notify.json"

	// How long --cancel waits after SIGTERM before it sends SIGKILL.
	cancelGrace = 5 * time.Second
	// How often --wait and --follow poll the ledger.
	jobPollInterval = 100 * time.Millisecond
)

// jobPool returns the ledger pool name for a detached job's liveness lease.
// User pool names cannot contain ':', so this can never collide with [pool:].
func jobPool(id string) string { return "job:" + id }

// JobsHome returns the directory holding one subdirectory per job:
// $CV_STATE_HOME/jobs, else $XDG_STATE_HOME/cv/jobs, else
// ~/.local/state/cv/jobs.
func JobsHome() (string, error) {
	if d := os.Getenv("CV_STATE_HOME"); d != "" {
		return filepath.Join(d, "jobs"), nil
	}
	if d := os.Getenv("XDG_STATE_HOME"); d != "" {
		return filepath.Join(d, "cv", "jobs"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("locating job registry: %w", err)
	}
	return filepath.Join(home, ".local", "state", "cv", "jobs"), nil
}

func jobDir(id string) (string, error) {
	// An id is a directory name we created. Refuse anything else, so an
	// id can never name a path outside the registry.
	if _, err := strconv.ParseUint(id, 10, 63); err != nil {
		return "", fmt.Errorf("invalid job id %q", id)
	}
	home, err := JobsHome()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(home, id)
	if _, err := os.Stat(filepath.Join(dir, "job.json")); err != nil {
		return "", fmt.Errorf("no job %s", id)
	}
	return dir, nil
}

// StartJobArgs describes a run to detach.
type StartJobArgs struct {
	Runner string
	Exe    string      // cv binary to run; os.Executable() of the caller
	Dir    string      // working directory
	Args   []string    // cv arguments, without --detach
	Env    []string    // environment for the run
	Notify *NotifySpec // optional end-of-job webhook or T3 notice
	Label  string      // optional name shown by -status
	About  string      // optional description of what the job is for
	Meta   map[string]string
	// Submission, when set, makes the start idempotent: of all starts
	// carrying the same key, one launches a job and the rest return it.
	// cv -d sets it, because a request the daemon received but did not
	// answer is retried locally.
	Submission string
	// Guarded marks a job submitted from inside a sandbox (guard.go).
	Guarded bool
}

// StartJob registers a new job and starts it. It returns once the job's
// process is running in its own session and holds its liveness lease.
func StartJob(args *StartJobArgs) (*Job, error) {
	job, cmd, _, err := startJobProcess(args)
	if err != nil {
		return nil, err
	}
	if cmd == nil {
		return job, nil // another start of the same submission launched it
	}
	// The job is now on its own; this short-lived caller must not wait for it.
	if err := cmd.Process.Release(); err != nil {
		return nil, err
	}
	return job, nil
}

// startJobProcess registers a new job and starts its detached worker
// without calling Process.Release(), so a long-lived daemon can wait on
// cmd for zero zombies and instant crash detection. When another start
// of the same submission got there first, it returns that job and a nil
// cmd, and launches nothing.
func startJobProcess(args *StartJobArgs) (*Job, *exec.Cmd, int64, error) {
	if args.Guarded {
		// Before anything is recorded: a guarded job that cannot be
		// guarded leaves no job behind.
		if args.Runner != "" {
			return nil, nil, 0, errRunnerGuarded
		}
		if _, err := guardShellPath(); err != nil {
			return nil, nil, 0, err
		}
	}
	home, err := JobsHome()
	if err != nil {
		return nil, nil, 0, err
	}
	if err := os.MkdirAll(home, 0o700); err != nil {
		return nil, nil, 0, err
	}

	// Allocate the next id. Mkdir is the atomic step: two callers racing
	// for the same number cannot both create the directory.
	next := uint64(1)
	entries, err := os.ReadDir(home)
	if err != nil {
		return nil, nil, 0, err
	}
	for _, e := range entries {
		if n, err := strconv.ParseUint(e.Name(), 10, 63); err == nil && n >= next {
			next = n + 1
		}
	}
	var dir string
	for {
		dir = filepath.Join(home, strconv.FormatUint(next, 10))
		err := os.Mkdir(dir, 0o700)
		if err == nil {
			break
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, nil, 0, err
		}
		next++
	}

	job := &Job{
		ID:      strconv.FormatUint(next, 10),
		Runner:  args.Runner,
		Dir:     args.Dir,
		Args:    args.Args,
		Env:     args.Env,
		Created: time.Now(),

		Submission: args.Submission,
		Label:      args.Label,
		About:      args.About,
		Meta:       args.Meta,
		Origin:     jobOriginFromEnv(args.Env),
		Guarded:    args.Guarded,
	}
	// The record and its notice are written before the key is claimed, so
	// a job that owns its key always has them, and whoever finishes a
	// launch its launcher died in launches the job as it was submitted.
	if err := writeJSONFile(filepath.Join(dir, "job.json"), job); err != nil {
		os.RemoveAll(dir)
		return nil, nil, 0, err
	}
	if args.Notify != nil {
		if err := writeJSONFile(filepath.Join(dir, jobNotifyFile), args.Notify); err != nil {
			os.RemoveAll(dir)
			return nil, nil, 0, err
		}
	}
	if args.Submission != "" {
		owner, err := claimSubmission(args.Submission, job.ID)
		if err != nil {
			os.RemoveAll(dir)
			return nil, nil, 0, err
		}
		if owner != job.ID {
			os.RemoveAll(dir)
			// The start that claimed the key may have died before
			// launching. Then this start launches it; if that start is
			// alive, the ledger lets only one of the two launch.
			return launchNeverStarted(args.Exe, owner, args.Guarded)
		}
		if afterSubmissionClaimed != nil {
			afterSubmissionClaimed()
		}
	}
	cmd, leaseID, err := launchJobProcess(args.Exe, dir, job, 1)
	if errors.Is(err, errAttemptTaken) {
		return job, nil, 0, nil // a waiter launched it first
	}
	if err != nil {
		os.RemoveAll(dir)
		return nil, nil, 0, err
	}
	return job, cmd, leaseID, nil
}

// afterSubmissionClaimed, when set by a test, runs between claiming a
// submission key and launching its job: where a launcher that dies
// leaves a job nobody has started.
var afterSubmissionClaimed func()

// launchNeverStarted launches job id if it has never been started, and
// returns the job. The cmd is nil when the job had already been launched,
// by this or any other process.
func launchNeverStarted(exe, id string, guarded bool) (*Job, *exec.Cmd, int64, error) {
	dir, err := jobDir(id)
	if err != nil {
		return nil, nil, 0, err
	}
	ledger, err := OpenLedger("")
	if err != nil {
		return nil, nil, 0, err
	}
	st, err := readJobStatusWithLedger(ledger, dir)
	if err != nil {
		ledger.Close()
		return nil, nil, 0, err
	}
	launches, err := ledger.Launches(jobPool(id))
	ledger.Close()
	if err != nil {
		return nil, nil, 0, err
	}
	job := st.Job
	if launches > 0 {
		return &job, nil, 0, nil
	}
	// This start launches it, so this start's caller counts too, and so
	// does this process: a waiter inside a sandbox that finishes a
	// launch launches a guarded job.
	job.Guarded = job.Guarded || guarded || SubmitterGuarded()
	cmd, leaseID, err := launchJobProcess(exe, dir, &job, 1)
	if errors.Is(err, errAttemptTaken) {
		return &job, nil, 0, nil
	}
	if err != nil {
		return nil, nil, 0, err
	}
	return &job, cmd, leaseID, nil
}

// launchJobProcess starts the job's attempt-th run: it claims the job's
// liveness lease, starts the job's process, and records the attempt.
// Claiming the lease before starting the process ensures there is no
// moment at which a started job looks interrupted. The claim succeeds
// only if attempt-1 runs came before it (errAttemptTaken otherwise), so
// launchers that saw the same history cannot both start the job, even
// one after the other.
func launchJobProcess(exe, dir string, job *Job, attempt int) (*exec.Cmd, int64, error) {
	// Resolved here, by the launcher, on every attempt: never taken from
	// the job's own environment. Empty for a job that is not guarded, so
	// a value in the submitted environment counts for nothing.
	guard := ""
	if job.Guarded {
		if job.Runner != "" {
			return nil, 0, errRunnerGuarded
		}
		var err error
		if guard, err = guardShellPath(); err != nil {
			return nil, 0, err
		}
	}
	ledger, err := OpenLedger("")
	if err != nil {
		return nil, 0, err
	}
	defer ledger.Close()

	token := newToken()
	leaseID, err := ledger.ClaimImmediate(&LeaseRequest{
		Pool:    jobPool(job.ID),
		Owner:   fmt.Sprintf("job %s in %s", job.ID, job.Dir),
		Token:   token,
		JobID:   job.ID,
		Attempt: attempt,
	})
	if errors.Is(err, errAttemptTaken) {
		return nil, 0, fmt.Errorf("job %s attempt %d: %w", job.ID, attempt, err)
	}
	if errors.Is(err, errPoolBusy) {
		return nil, 0, fmt.Errorf("job %s is already running", job.ID)
	}
	if err != nil {
		return nil, 0, err
	}
	started := false
	defer func() {
		if !started {
			_ = ledger.End(leaseID)
		}
	}()

	// A fresh attempt starts without the previous attempt's verdict.
	os.Remove(filepath.Join(dir, "result"))
	os.Remove(filepath.Join(dir, "cancelled"))

	job.Attempts = attempt
	job.LeaseID = leaseID
	job.Token = token
	if err := writeJSONFile(filepath.Join(dir, "job.json"), job); err != nil {
		return nil, 0, err
	}
	notifyPath := filepath.Join(dir, jobNotifyFile)
	var notify NotifySpec
	if attempt == 1 && readJSONFile(notifyPath, &notify) == nil {
		if err := ledger.RegisterJobNotice(job.ID, leaseID, &notify); err != nil {
			return nil, 0, err
		}
		// The ledger holds it now, and scrubs its token once delivered.
		os.Remove(notifyPath)
	} else {
		_ = ledger.UpdateJobNoticeLease(job.ID, leaseID)
	}

	log, err := os.OpenFile(filepath.Join(dir, "log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, 0, err
	}
	defer log.Close()
	if job.Attempts > 1 {
		fmt.Fprintf(log, "cv: job %s resumed (attempt %d)\n", job.ID, job.Attempts)
	}

	// Pass the job token as the first argument so it stays visible in the
	// kernel process command line for PID verification; EnterJob strips it
	// from os.Args before flag parsing.
	cmdArgs := make([]string, 0, len(job.Args)+1)
	cmdArgs = append(cmdArgs, jobTokenArgPrefix+token)
	cmdArgs = append(cmdArgs, job.Args...)

	cmd := exec.Command(exe, cmdArgs...)
	cmd.Dir = job.Dir
	cmd.Env = append(append([]string{}, job.Env...),
		jobDirEnv+"="+dir,
		jobLeaseEnv+"="+strconv.FormatInt(leaseID, 10),
		jobTokenEnv+"="+token,
		guardShellEnv+"="+guard,
	)
	cmd.Stdout = log
	cmd.Stderr = log
	cmd.SysProcAttr = detachedProcAttr()
	if err := cmd.Start(); err != nil {
		return nil, 0, fmt.Errorf("starting job: %w", err)
	}
	started = true
	pid := cmd.Process.Pid
	_ = ledger.SetProcess(leaseID, pid, pid, token)
	if err := os.WriteFile(filepath.Join(dir, "pid"), []byte(strconv.Itoa(pid)+"\n"), 0o600); err != nil {
		return cmd, leaseID, err
	}
	return cmd, leaseID, nil
}

// EnterJob is called by cv at startup, before flag parsing. If this
// process is a detached job it strips its internal command-line token
// argument, adopts and renews its ledger liveness lease, and returns a
// function that records the exit code, releases the lease immediately,
// and delivers any end-of-job notification. Otherwise it returns nil.
func EnterJob() (finish func(exitCode int)) {
	if len(os.Args) > 1 && strings.HasPrefix(os.Args[1], jobTokenArgPrefix) {
		os.Args = append(os.Args[:1], os.Args[2:]...)
	}
	dir := os.Getenv(jobDirEnv)
	if dir == "" {
		return nil
	}
	leaseStr := os.Getenv(jobLeaseEnv)
	token := os.Getenv(jobTokenEnv)
	// Remove the job-supervisor markers so a recipe that itself invokes cv
	// is never mistaken for the job supervisor.
	os.Unsetenv(jobDirEnv)
	os.Unsetenv(jobLeaseEnv)
	// A guarded job: every command this process starts goes through the
	// guard shell. Said once in the job's log, which is where a failure
	// under the guard will be read.
	if guardShell = os.Getenv(guardShellEnv); guardShell != "" {
		fmt.Fprintf(os.Stderr, "cv: guarded job (submitted from inside a sandbox): commands run through %s\n", guardShell)
	}
	os.Unsetenv(guardShellEnv)

	jobID := filepath.Base(dir)
	currentJobID = jobID
	inheritedJobID = os.Getenv(JobIDEnv) // the submitter's job, if any (admission.go)
	// A supervisor holds no slot of its own tree and passes none down, and a
	// resumed attempt starts without the last one's implicit-pool marker.
	os.Unsetenv(heldLeasesEnv)
	_ = os.Remove(filepath.Join(dir, implicitMarker))
	warnIfThrottled()
	// Recipes see which job they run in, and a job one of them submits
	// records it as its parent (JobOrigin.ParentJob).
	os.Setenv(JobIDEnv, jobID)
	var ledger *Ledger
	var lease *Lease
	if leaseID, err := strconv.ParseInt(leaseStr, 10, 64); err == nil && leaseID > 0 {
		if l, err := OpenLedger(""); err == nil {
			ledger = l
			pid := os.Getpid()
			_ = ledger.SetProcess(leaseID, pid, pid, token)
			if adopted, err := ledger.Adopt(leaseID); err == nil {
				lease = adopted
			}
		}
	}

	// The job watches how long it takes, and says so when that is longer
	// than it should be (impatience.go).
	stopWatch := startJobWatch(jobID, dir)
	stopBusy := startBusySampler(dir)

	// Serialize shutdown between SIGTERM and normal return so SIGTERM never
	// calls os.Exit mid-webhook-delivery while holding a 30 s delivery claim.
	var finishMu sync.Mutex
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM)
	doneCh := make(chan struct{})
	go func() {
		select {
		case <-sigCh:
			finishMu.Lock()
			killActiveRecipes(3 * time.Second)
			if lease != nil {
				_ = lease.Release()
			}
			if ledger != nil {
				_ = ledger.Close()
			}
			os.Exit(143)
		case <-doneCh:
		}
	}()

	return func(exitCode int) {
		stopBusy()
		stopWatch()
		signal.Stop(sigCh)
		close(doneCh)
		finishMu.Lock()
		defer finishMu.Unlock()
		cancelled := fileExists(filepath.Join(dir, "cancelled"))
		// Write the result before releasing the lease so the instant the
		// lease ends, any reader sees the terminal verdict rather than
		// "interrupted".
		if !cancelled {
			_ = writeJSONFile(filepath.Join(dir, "result"), &jobResult{ExitCode: exitCode, Finished: time.Now()})
		}
		if lease != nil {
			_ = lease.Release()
		}
		if ledger != nil {
			// When cancelled, CancelJob delivers the notice once the process
			// group has exited, avoiding a race on the single-use claim.
			if !cancelled || fileExists(filepath.Join(dir, runnerCancelFile)) {
				ledger.DeliverJobNotice(jobID)
			}
			_ = ledger.Close()
		}
	}
}

// JobStatusOf returns the job with the given id and its current state.
// It first sends the notices of jobs whose leases have lapsed.
func JobStatusOf(id string) (*JobStatus, error) { return jobStatusOf(id, true) }

// jobStatusOf is JobStatusOf. A reader that must not act, such as the MCP
// interface, passes sweep false and leaves notices to their own paths.
func jobStatusOf(id string, sweep bool) (*JobStatus, error) {
	dir, err := jobDir(id)
	if err != nil {
		return nil, err
	}
	ledger, err := OpenLedger("")
	if err != nil {
		return nil, err
	}
	defer ledger.Close()
	if sweep {
		ledger.SweepJobNotices()
	}
	st, err := readJobStatusWithLedger(ledger, dir)
	if err == nil && st.State == JobRunning {
		if flagged := ledger.possibleDeadlocks(); len(flagged) > 0 {
			leases, _ := ledger.JobLeases()
			if note := deadlockNote(leases[st.ID], flagged); note != "" {
				st.Note = note
			}
		}
	}
	return st, err
}

func readJobStatusWithLedger(ledger *Ledger, dir string) (*JobStatus, error) {
	st := &JobStatus{}
	if err := readJSONFile(filepath.Join(dir, "job.json"), &st.Job); err != nil {
		return nil, err
	}
	if st.Origin == nil {
		st.Origin = jobOriginFromEnv(st.Env)
	}
	if st.Submission != "" {
		owner, err := ledger.SubmissionOwner(st.Submission)
		if err != nil {
			return nil, err
		}
		if owner != st.ID {
			return nil, errJobNotClaimed
		}
	}
	running, err := jobIsRunningWithLedger(ledger, st.ID)
	if err != nil {
		return nil, err
	}
	st.Impatience = readJobImpatience(dir)
	if st.Runner != "" {
		st.Leg = readRunnerLeg(dir)
	}
	var res jobResult
	switch {
	case running:
		st.State = JobRunning
		if reason := readCapacityWait(dir); reason != "" {
			st.Note = reason
		}
	case fileExists(filepath.Join(dir, "cancelled")):
		st.State = JobCancelled
	case readJSONFile(filepath.Join(dir, "result"), &res) == nil:
		st.ExitCode = res.ExitCode
		st.Finished = res.Finished
		if res.ExitCode == 0 {
			st.State = JobDone
		} else {
			st.State = JobFailed
			if note := starvedNote(st); note != "" {
				st.Note = note
			}
		}
	case jobWorkerAlive(ledger, st.ID):
		// Its lease lapsed while a loaded machine stalled it, but its
		// worker lives on and will reclaim the lease (🎯T28). Calling it
		// interrupted would notify too early and let a resume launch a
		// second copy.
		st.State = JobRunning
		if reason := readCapacityWait(dir); reason != "" {
			st.Note = reason
		}
	default:
		st.State = JobInterrupted
	}
	if st.Runner != "" && st.State == JobRunning {
		if fileExists(filepath.Join(dir, runnerCancelFile)) {
			st.Note = fmt.Sprintf("runner %s: cancellation requested", st.Runner)
		} else if st.Leg != nil && st.Leg.State != string(JobRunning) {
			st.Note = fmt.Sprintf("runner %s: %s", st.Runner, st.Leg.State)
		}
	}
	return st, nil
}

// starvedNote is set on a failed job whose run shared a machine whose
// load was above its core count, when that load came from other work.
// A job that saturates the CPU by itself is not starved. A recipe or
// test timeout is wall clock, so time spent starved counts against it;
// the record says starved so that timeout is not read as a test failure
// alone.
func starvedNote(st *JobStatus) string {
	if st == nil || st.Impatience == nil || st.Impatience.Use == nil {
		return ""
	}
	u := st.Impatience.Use
	busy := u.BusyPct
	if busy < 90 {
		if dir, err := jobDir(st.ID); err == nil {
			if pct, ok := readBusyPct(dir); ok {
				busy = pct
			}
		}
	}
	if busy < 90 {
		return ""
	}
	own := u.Busy() * 100
	if busy-own < 25 {
		return ""
	}
	return "starved"
}

const cpuBusyFile = "cpu_busy"

func readBusyPct(dir string) (float64, bool) {
	data, err := os.ReadFile(filepath.Join(dir, cpuBusyFile))
	if err != nil {
		return 0, false
	}
	v, err := strconv.ParseFloat(strings.TrimSpace(string(data)), 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

// startBusySampler records the machine's CPU utilisation during the run
// so a failed job can say it was starved from samples taken while it ran.
func startBusySampler(dir string) func() {
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		var max float64
		sample := func() {
			pct, err := hostCPUBusyPercent()
			if err != nil {
				return
			}
			if pct > max {
				max = pct
				_ = os.WriteFile(filepath.Join(dir, cpuBusyFile), []byte(strconv.FormatFloat(max, 'f', 1, 64)), 0o600)
			}
		}
		t := time.NewTicker(5 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				sample()
			}
		}
	}()
	return func() {
		close(stop)
		<-done
	}
}

// jobIsRunningWithLedger reports whether the job holds a live lease in the ledger.
// jobStillRunning is jobIsRunningWithLedger for a wait: a ledger that
// stays busy past its patience (a heavily loaded machine) means the
// answer is not known yet, so the wait goes on instead of failing.
func jobStillRunning(ledger *Ledger, id string) (bool, error) {
	running, err := jobIsRunningWithLedger(ledger, id)
	if isBusy(err) {
		return true, nil
	}
	return running, err
}

// jobWorkerAlive reports whether the process of the job's latest launch
// is still alive, verified by its token so a reused pid never counts. A
// worker stalled past its lease (a heavily loaded machine) shows as
// interrupted until it reclaims the lease (🎯T22); a wait must not end
// on that.
func jobWorkerAlive(ledger *Ledger, id string) bool {
	var pid int
	var token string
	err := ledger.db.QueryRow(`SELECT pid, token FROM lease WHERE pool = ? ORDER BY id DESC LIMIT 1`, jobPool(id)).Scan(&pid, &token)
	return err == nil && pid > 0 && token != "" && processHasToken(pid, token)
}

// waitIsOver reports whether a wait can end with st: the job has ended
// and its worker is gone.
func waitIsOver(ledger *Ledger, id string, st *JobStatus) bool {
	switch st.State {
	case JobRunning:
		return false
	case JobInterrupted:
		return !jobWorkerAlive(ledger, id)
	}
	return true
}

func jobIsRunningWithLedger(ledger *Ledger, id string) (bool, error) {
	holders, err := ledger.Holders(jobPool(id))
	if err != nil {
		return false, err
	}
	return len(holders) > 0, nil
}

// ListJobs returns every registered job, oldest first. It first sends the
// notices of jobs whose leases have lapsed.
func ListJobs() ([]*JobStatus, error) { return listJobs(true) }

// listJobs is ListJobs, with the sweep optional as in jobStatusOf.
func listJobs(sweep bool) ([]*JobStatus, error) {
	home, err := JobsHome()
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(home)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var ids []uint64
	for _, e := range entries {
		if n, err := strconv.ParseUint(e.Name(), 10, 63); err == nil {
			ids = append(ids, n)
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })

	ledger, err := OpenLedger("")
	if err != nil {
		return nil, err
	}
	defer ledger.Close()
	if sweep {
		ledger.SweepJobNotices()
	}
	leasesByJob, _ := ledger.JobLeases()
	flagged := ledger.possibleDeadlocks()

	var jobs []*JobStatus
	for _, n := range ids {
		st, err := readJobStatusWithLedger(ledger, filepath.Join(home, strconv.FormatUint(n, 10)))
		if err != nil {
			continue // a directory still being created, or damaged
		}
		if st.State == JobRunning {
			st.Leases = leasesByJob[st.ID]
			if note := deadlockNote(st.Leases, flagged); note != "" {
				st.Note = note
			}
		} else if st.State == JobFailed {
			if note := starvedNote(st); note != "" {
				st.Note = note
			}
		}
		jobs = append(jobs, st)
	}
	return jobs, nil
}

// WaitJob blocks until the job is no longer running and returns its status.
// A job whose launcher died before starting it is started first, with exe.
// When cv daemon is running it waits on the daemon for instant wakeup,
// falling back seamlessly to polling ledger.db if the daemon is absent or
// restarts mid-wait.
func WaitJob(exe, id string) (*JobStatus, error) {
	if _, err := jobDir(id); err != nil {
		return nil, err
	}
	_, cmd, _, err := launchNeverStarted(exe, id, false)
	if err != nil {
		return nil, err
	}
	if cmd != nil {
		if err := cmd.Process.Release(); err != nil {
			return nil, err
		}
	}
	if st, ok, err := tryDaemonWaitJob(id); ok {
		return st, err
	}
	return waitJobLedger(context.Background(), id)
}

func waitJobLedger(ctx context.Context, id string) (*JobStatus, error) {
	dir, err := jobDir(id)
	if err != nil {
		return nil, err
	}
	ledger, err := OpenLedger("")
	if err != nil {
		return nil, err
	}
	defer ledger.Close()
	ticker := time.NewTicker(jobPollInterval)
	defer ticker.Stop()

	for {
		running, err := jobStillRunning(ledger, id)
		if err != nil {
			return nil, err
		}
		if !running {
			st, err := readJobStatusWithLedger(ledger, dir)
			if err != nil && !isBusy(err) {
				return nil, err
			}
			if err == nil && waitIsOver(ledger, id, st) {
				ledger.DeliverJobNotice(id)
				return st, nil
			}
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
		}
	}
}

// CopyJobLog writes the job's log to w. With follow set it keeps writing
// as the log grows, until the job stops running.
func CopyJobLog(id string, w io.Writer, follow bool) error {
	dir, err := jobDir(id)
	if err != nil {
		return err
	}
	f, err := os.Open(filepath.Join(dir, "log"))
	if err != nil {
		return err
	}
	defer f.Close()

	var ledger *Ledger
	if follow {
		ledger, err = OpenLedger("")
		if err != nil {
			return err
		}
		defer ledger.Close()
	}

	for {
		// Ask before reading: a job that stops between the two has
		// written everything it will, and this read collects it.
		running := false
		if follow {
			if running, err = jobIsRunningWithLedger(ledger, id); err != nil {
				return err
			}
		}
		if _, err := io.Copy(w, f); err != nil {
			return err
		}
		if !running {
			return nil
		}
		time.Sleep(jobPollInterval)
	}
}

// CancelJob stops a running job and the recipes it started.
func CancelJob(id string) error {
	dir, err := jobDir(id)
	if err != nil {
		return err
	}
	var job Job
	if err := readJSONFile(filepath.Join(dir, "job.json"), &job); err != nil {
		return err
	}
	if job.Runner != "" {
		ctx, cancel := context.WithTimeout(context.Background(), runnerCancelWait)
		defer cancel()
		return requestRunnerCancel(ctx, id, dir)
	}
	ledger, err := OpenLedger("")
	if err != nil {
		return err
	}
	defer ledger.Close()

	holders, err := ledger.ActiveHolders(jobPool(id))
	if err != nil {
		return err
	}
	if len(holders) == 0 {
		return fmt.Errorf("job %s is not running", id)
	}
	if err := os.WriteFile(filepath.Join(dir, "cancelled"), nil, 0o600); err != nil {
		return err
	}
	for _, h := range holders {
		pgid := h.PGID
		if pgid <= 1 {
			pgid = h.PID
		}
		if err := killVerifiedProcessGroup(pgid, h.Token, cancelGrace); err != nil {
			return err
		}
		if err := ledger.Revoke(h.ID); err != nil {
			return err
		}
	}
	ledger.DeliverJobNotice(id)
	return nil
}

// ResumeJob starts a job again from its stored description. A running job
// is refused; any other state is accepted, so a failed job can be retried.
//
// guarded says the caller is inside a sandbox (SubmitterGuarded): the
// job then runs under the guard from now on, whatever its record said.
func ResumeJob(exe, id string, guarded bool) error {
	cmd, _, err := resumeJobProcess(exe, id, false, guarded)
	if err != nil {
		return err
	}
	return cmd.Process.Release()
}

// ResumeInterrupted starts every interrupted job again and returns their
// ids. A job another process resumes first is skipped, not started twice.
// guarded is as for ResumeJob.
func ResumeInterrupted(exe string, guarded bool) ([]string, error) {
	cmds, err := resumeInterruptedProcesses(exe, guarded)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, c := range cmds {
		if err := c.cmd.Process.Release(); err != nil {
			return ids, err
		}
		ids = append(ids, c.id)
	}
	return ids, nil
}

type resumedJob struct {
	id      string
	cmd     *exec.Cmd
	leaseID int64
}

func resumeInterruptedProcesses(exe string, guarded bool) ([]resumedJob, error) {
	jobs, err := ListJobs()
	if err != nil {
		return nil, err
	}
	var resumed []resumedJob
	for _, j := range jobs {
		if j.State != JobInterrupted {
			continue
		}
		cmd, leaseID, err := resumeJobProcess(exe, j.ID, true, guarded)
		if errors.Is(err, errAttemptTaken) || errors.Is(err, errJobNotInterrupted) || errors.Is(err, errJobRunning) {
			continue
		}
		if err != nil {
			return resumed, err
		}
		resumed = append(resumed, resumedJob{j.ID, cmd, leaseID})
	}
	return resumed, nil
}

// errJobRunning: a resume found the job still running.
var errJobRunning = errors.New("job is still running")

// errJobNotInterrupted: a resume of interrupted jobs found this one
// running or finished by the time it looked again.
var errJobNotInterrupted = errors.New("job is no longer interrupted")

// resumeJobProcess starts job id once more. With onlyInterrupted, it
// starts the job only if it is interrupted. The launch is the one after
// the launches counted here, so of two resumers that counted the same
// history, one starts the job.
//
// guarded says who asked: a resume from inside a sandbox makes the job
// guarded, and the record keeps that for every later attempt. Nothing
// here, and nothing a requester can say, takes the mark off.
func resumeJobProcess(exe, id string, onlyInterrupted, guarded bool) (*exec.Cmd, int64, error) {
	dir, err := jobDir(id)
	if err != nil {
		return nil, 0, err
	}
	ledger, err := OpenLedger("")
	if err != nil {
		return nil, 0, err
	}
	// Count before reading the state: a launch after the count makes the
	// claim below fail, whatever the state read says.
	launches, err := ledger.Launches(jobPool(id))
	if err != nil {
		ledger.Close()
		return nil, 0, err
	}
	st, err := readJobStatusWithLedger(ledger, dir)
	ledger.Close()
	if err != nil {
		return nil, 0, err
	}
	if st.State == JobRunning {
		// Its lease may have lapsed in a stall, but its runner is alive
		// (🎯T28): a second launch would collide with it (🎯T30).
		return nil, 0, errJobRunning
	}
	if onlyInterrupted && st.State != JobInterrupted {
		return nil, 0, errJobNotInterrupted
	}
	job := st.Job
	job.Guarded = job.Guarded || guarded
	return launchJobProcess(exe, dir, &job, launches+1)
}

// RemoveJob deletes a job's record. A running job is refused.
func RemoveJob(id string) error {
	dir, err := jobDir(id)
	if err != nil {
		return err
	}
	ledger, err := OpenLedger("")
	if err != nil {
		return err
	}
	defer ledger.Close()
	running, err := jobIsRunningWithLedger(ledger, id)
	if err != nil {
		return err
	}
	if running {
		return fmt.Errorf("job %s is running", id)
	}
	return os.RemoveAll(dir)
}

func writeJSONFile(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func readJSONFile(path string, v any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, v)
}

func claimSubmission(submission, jobID string) (string, error) {
	ledger, err := OpenLedger("")
	if err != nil {
		return "", err
	}
	defer ledger.Close()
	return ledger.ClaimSubmission(submission, jobID)
}

// NewSubmissionKey returns a fresh key for StartJobArgs.Submission.
func NewSubmissionKey() string { return newToken() }
