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
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Job is the stored description of a detached run.
type Job struct {
	Runner string `json:"runner,omitempty"`
	ID     string `json:"id"`
	// UID names this job and no other, for good: the ledger wrote it when
	// it reserved the id (Ledger.ReserveJobID), and a record whose uid is
	// not the ledger's for its id is not that job. A job from before ids
	// were reserved has none (JobUID then makes one from its creation).
	UID  string   `json:"uid,omitempty"`
	Dir  string   `json:"dir"`  // working directory the run starts in
	Args []string `json:"args"` // cv arguments, without --detach
	Env  []string `json:"env"`  // environment captured at --detach, without its secrets
	// Withheld names the variables of that environment whose values are
	// secrets. The record never holds the values (secretenv.go).
	Withheld []string `json:"env_withheld,omitempty"`
	// offeredEnv is the environment of whoever asked for this launch: a
	// resume takes from it the withheld values nothing else still has.
	secretArgs []string // original arguments only while preparing a launch
	offeredEnv []string
	Created    time.Time `json:"created"`            // when --detach was called
	Attempts   int       `json:"attempts"`           // how many times the job has been started
	LeaseID    int64     `json:"lease_id,omitempty"` // ledger lease of the latest attempt
	Token      string    `json:"token,omitempty"`    // UUID identifying the latest attempt's process group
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
	// Guarded says the job was submitted from inside the guard, so every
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

	// The two below are said by the job watch (jobwatch.go) and by nothing
	// else. The status commands show both as interrupted, as they always
	// have: a job in either can be started with -resume.
	//
	// jobUnstarted: the job has a record and the ledger has no launch of
	// it. Its launcher has not got that far, or died before it did.
	jobUnstarted JobState = "unstarted"
	// jobUnreadable: the job's record, its result or its cancelled marker
	// is there and cannot be believed. It says nothing of how the job
	// ended, and it is not "interrupted": nothing may take it for a job
	// that stopped without a result.
	jobUnreadable JobState = "unreadable"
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
	// unreadable says the job is shown as interrupted because its record or
	// its result cannot be believed (jobUnreadable), and why.
	unreadable string
}

var currentJobID string

// CurrentJobID returns this process's detached job id, or "" if not a
// detached job.
func CurrentJobID() string { return currentJobID }

// jobResult is what a job writes as it ends. UID, Attempt and LeaseID say
// whose ending it is: which job, and which launch of it. A result is how
// that launch of that job ended and no other, so a reader that finds a later
// launch in the ledger, or another job in the directory, does not take it
// for theirs. Attempt and lease ids repeat from one ledger to the next; the
// uid does not. A result from before ids were reserved has none of the
// three (whoseEnding).
type jobResult struct {
	ExitCode int       `json:"exit_code"`
	Finished time.Time `json:"finished"`
	UID      string    `json:"uid,omitempty"`
	Attempt  int       `json:"attempt,omitempty"`
	LeaseID  int64     `json:"lease_id,omitempty"`
}

// A jobMark is what the cancelled marker says: which launch of which job
// was cancelled. A marker from before ids were reserved is an empty file.
type jobMark struct {
	UID     string `json:"uid,omitempty"`
	Attempt int    `json:"attempt,omitempty"`
	LeaseID int64  `json:"lease_id,omitempty"`
}

// Which launch of its job this process is: the attempt, the ledger lease
// and the token its launcher gave it. All zero when it is no job; the
// attempt is 0 when it was started by a cv that did not say.
var (
	currentJobAttempt int
	currentJobLease   int64
	currentJobToken   string
)

// readJobResult reads the result in dir. has is false when there is none.
// An error means there is one and it does not say how a job ended: it is
// cut short, it is not JSON, or it lacks the exit code or the time, which
// every result a job writes has. Whose ending it is, is for whoseEnding.
func readJobResult(dir string) (res jobResult, has bool, err error) {
	data, err := os.ReadFile(filepath.Join(dir, "result"))
	if errors.Is(err, os.ErrNotExist) {
		return jobResult{}, false, nil
	}
	if err != nil {
		return jobResult{}, true, err
	}
	var raw struct {
		ExitCode *int       `json:"exit_code"`
		Finished *time.Time `json:"finished"`
		UID      string     `json:"uid"`
		Attempt  int        `json:"attempt"`
		LeaseID  int64      `json:"lease_id"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return jobResult{}, true, fmt.Errorf("its result is not JSON: %w", err)
	}
	switch {
	case raw.ExitCode == nil:
		return jobResult{}, true, errors.New("its result has no exit code")
	case raw.Finished == nil || raw.Finished.IsZero():
		return jobResult{}, true, errors.New("its result does not say when it finished")
	case raw.Attempt < 0 || raw.LeaseID < 0:
		return jobResult{}, true, errors.New("its result names a launch below 1")
	}
	return jobResult{ExitCode: *raw.ExitCode, Finished: *raw.Finished, UID: raw.UID, Attempt: raw.Attempt, LeaseID: raw.LeaseID}, true, nil
}

// readJobMark reads the cancelled marker in dir. has is false when there is
// none. An empty file is the marker cv wrote before a marker named its
// launch, and reads as one that names none; anything else must be a JSON
// object (null, a list and a string are not markers). Whether a marker that
// names no job is an ending at all is for whoseEnding: it is only for a job
// from before ids were reserved.
func readJobMark(dir string) (mark jobMark, has bool, err error) {
	data, err := os.ReadFile(filepath.Join(dir, "cancelled"))
	if errors.Is(err, os.ErrNotExist) {
		return jobMark{}, false, nil
	}
	if err != nil {
		return jobMark{}, true, err
	}
	text := strings.TrimSpace(string(data))
	if text == "" {
		return jobMark{}, true, nil
	}
	if !strings.HasPrefix(text, "{") || json.Unmarshal(data, &mark) != nil || mark.Attempt < 0 || mark.LeaseID < 0 {
		return jobMark{}, true, errors.New("its cancelled marker cannot be read")
	}
	return mark, true, nil
}

// writeJobMark marks the launch (attempt, leaseID) of job uid, in dir,
// cancelled.
func writeJobMark(dir, uid string, attempt int, leaseID int64) error {
	return writeJSONFile(filepath.Join(dir, "cancelled"), &jobMark{UID: uid, Attempt: attempt, LeaseID: leaseID})
}

// launchOwnsDir reports whether dir is still the directory of the launch
// that was given token, and if it is, which job that is (its uid, "" for a
// job from before ids were reserved) and which launch.
//
// A job's process is told its directory by path when it starts, and may
// outlive what was at that path: a registry that is moved aside and started
// again gives the same path to another job, whose attempt and lease numbers
// are the same small numbers. The record in the directory names the token
// of its latest launch (launchJobProcess), and no two launches share one.
// So a process writes how it ended only into a directory whose record names
// its own token: never into another job's, and never over a later launch of
// its own job. A process that was given no token (a launcher from before
// they were) cannot be told apart, and is believed.
func launchOwnsDir(dir, token string) (uid string, attempt int, err error) {
	var record struct {
		ID       string `json:"id"`
		UID      string `json:"uid"`
		Attempts int    `json:"attempts"`
		Token    string `json:"token"`
	}
	if err := readJSONFile(filepath.Join(dir, "job.json"), &record); err != nil {
		return "", 0, fmt.Errorf("the record in %s cannot be read: %w", dir, err)
	}
	if record.ID != filepath.Base(dir) {
		return "", 0, fmt.Errorf("%s holds the record of job %.20q", dir, record.ID)
	}
	if token != "" && record.Token != token {
		return "", 0, fmt.Errorf("%s now holds another launch's record: the registry was replaced, or the job was launched again", dir)
	}
	return record.UID, record.Attempts, nil
}

// markOwnJobCancelled is a job's own process marking its launch cancelled
// (a runner leg that was cancelled on the runner). It marks nothing in a
// directory that is no longer its launch's.
func markOwnJobCancelled(dir string) error {
	uid, attempt, err := launchOwnsDir(dir, currentJobToken)
	if err != nil {
		return err
	}
	return writeJobMark(dir, uid, cmp.Or(currentJobAttempt, attempt), currentJobLease)
}

const (
	jobDirEnv = "CV_JOB_DIR" // set for the job's own process, naming its directory
	// JobIDEnv names the job a process runs in. A job's process sets it
	// for its recipes; it does not mark the job supervisor itself.
	JobIDEnv          = "CV_JOB_ID"
	jobLeaseEnv       = "CV_JOB_LEASE"    // ledger lease id held by the job's process
	jobAttemptEnv     = "CV_JOB_ATTEMPT"  // which launch of the job the process is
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
	if d := jobStateOverride(); d != "" {
		return filepath.Join(d, "jobs"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("locating job registry: %w", err)
	}
	return filepath.Join(home, ".local", "state", "cv", "jobs"), nil
}

func jobStateOverride() string {
	if d := os.Getenv("CV_STATE_HOME"); d != "" {
		return d
	}
	if d := os.Getenv("XDG_STATE_HOME"); d != "" {
		return filepath.Join(d, "cv")
	}
	return ""
}

// The ledger lease arbitrates attempts, but it does not protect a
// read-modify-write against maintenance. Waiters already lock the directory,
// so use a separate inode that survives a rename of job.json.
func lockRecord(dir string) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(dir, "record.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := lockExclusive(f); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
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
	// Guarded marks a job submitted from inside the guard (guard.go).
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

	// The id is reserved in the ledger before anything is made under it
	// (Ledger.ReserveJobID): one transaction gives this job an id no job
	// has had and none will have. The directories alone do not say which
	// ids are spent, because -clean-jobs removes them, and neither does
	// "the highest id anything has used so far" read at some earlier
	// moment: a launcher that read it, paused, and made its directory after
	// another job had come and been cleaned away took that job's id, and
	// with it that job's launch in the ledger.
	var (
		next uint64
		uid  string
		dir  string
	)
	for {
		floor, err := highestJobDir(home)
		if err != nil {
			return nil, nil, 0, err
		}
		if next, uid, err = reserveJobID(floor); err != nil {
			return nil, nil, 0, err
		}
		if afterJobIDReserved != nil {
			afterJobIDReserved(next)
		}
		dir = filepath.Join(home, strconv.FormatUint(next, 10))
		err = os.Mkdir(dir, 0o700)
		if err == nil {
			break
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, nil, 0, err
		}
		// A directory nobody reserved this id for: one a hand put there
		// after the listing above. It is not this job's. The id stays
		// spent, and the next reservation is above it.
	}

	// Hold the same lock as a waiter or resumer from before the record
	// is visible, so only one launcher prepares its secrets at a time.
	lock, err := lockRecord(dir)
	if err != nil {
		os.RemoveAll(dir)
		return nil, nil, 0, err
	}
	defer lock.Close()

	job := &Job{
		ID:      strconv.FormatUint(next, 10),
		UID:     uid,
		Runner:  args.Runner,
		Dir:     args.Dir,
		Args:    slices.Clone(args.Args),
		Env:     args.Env,
		Created: time.Now(),

		Submission: args.Submission,
		Label:      args.Label,
		About:      args.About,
		Meta:       maps.Clone(args.Meta),
		Origin:     jobOriginFromEnv(args.Env),
		Guarded:    args.Guarded,
	}
	// The secrets in the environment are kept apart from the record, and
	// first: the record never holds them, and a launch finds them.
	scrubFields(job)
	if err := writeJobSecrets(job.ID, job.UID, withholdJobEnv(job), job.secretArgs); err != nil {
		os.RemoveAll(dir)
		return nil, nil, 0, fmt.Errorf("keeping job %s's withheld environment: %w", job.ID, err)
	}
	// The record and its notice are written before the key is claimed, so
	// a job that owns its key always has them, and whoever finishes a
	// launch its launcher died in launches the job as it was submitted.
	if err := writeJSONFile(filepath.Join(dir, "job.json"), job); err != nil {
		os.RemoveAll(dir)
		removeJobSecrets(job.ID)
		return nil, nil, 0, err
	}
	if args.Notify != nil {
		if err := writeJSONFile(filepath.Join(dir, jobNotifyFile), args.Notify); err != nil {
			os.RemoveAll(dir)
			removeJobSecrets(job.ID)
			return nil, nil, 0, err
		}
	}
	if args.Submission != "" {
		owner, err := claimSubmission(args.Submission, job.ID)
		if err != nil {
			os.RemoveAll(dir)
			removeJobSecrets(job.ID)
			return nil, nil, 0, err
		}
		if owner != job.ID {
			os.RemoveAll(dir)
			removeJobSecrets(job.ID)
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

// highestJobDir is the highest id that has a directory in home.
func highestJobDir(home string) (uint64, error) {
	entries, err := os.ReadDir(home)
	if err != nil {
		return 0, err
	}
	var highest uint64
	for _, e := range entries {
		if n, err := strconv.ParseUint(e.Name(), 10, 63); err == nil && n > highest {
			highest = n
		}
	}
	return highest, nil
}

func reserveJobID(floor uint64) (uint64, string, error) {
	ledger, err := OpenLedger("")
	if err != nil {
		return 0, "", err
	}
	defer ledger.Close()
	return ledger.ReserveJobID(floor)
}

// afterJobIDReserved, when set by a test, runs between a job's id being
// reserved and its directory being made: where a launcher can pause for as
// long as it likes while other jobs come and go.
var afterJobIDReserved func(id uint64)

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
	lock, err := lockRecord(dir)
	if err != nil {
		return nil, nil, 0, err
	}
	defer lock.Close()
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
	// does this process: a waiter inside the guard that finishes a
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
	// A refused launch must leave the previous attempt and its verdict
	// intact. Prepare the environment before adding a launch to the ledger.
	launchEnv, missingEnv, err := jobLaunchEnv(job, job.offeredEnv)
	if err != nil {
		return nil, 0, err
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
	if len(missingEnv) > 0 {
		// Names only. The job runs: most jobs never read them, and one
		// that does fails where it reads, under this line.
		fmt.Fprintf(log, "cv: job %s runs without these environment variables: %s. cv withholds secret values from a job's record and forgets them when the job ends. To run with them, resume the job from a shell that has them set, or submit it again.\n",
			job.ID, strings.Join(missingEnv, ", "))
	}

	// Pass the job token as the first argument so it stays visible in the
	// kernel process command line for PID verification; EnterJob strips it
	// from os.Args before flag parsing.
	cmdArgs := make([]string, 0, len(job.Args)+1)
	cmdArgs = append(cmdArgs, jobTokenArgPrefix+token)
	if job.secretArgs != nil {
		cmdArgs = append(cmdArgs, job.secretArgs...)
	} else {
		cmdArgs = append(cmdArgs, job.Args...)
	}

	cmd := exec.Command(exe, cmdArgs...)
	cmd.Dir = job.Dir
	cmd.Env = append(launchEnv,
		jobDirEnv+"="+dir,
		jobLeaseEnv+"="+strconv.FormatInt(leaseID, 10),
		jobAttemptEnv+"="+strconv.Itoa(attempt),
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
	currentJobAttempt, _ = strconv.Atoi(os.Getenv(jobAttemptEnv))
	currentJobToken = token
	os.Unsetenv(jobAttemptEnv)
	// A guarded job: every command this process starts goes through the
	// guard shell. Said once in the job's log, which is where a failure
	// under the guard will be read.
	if guardShell = os.Getenv(guardShellEnv); guardShell != "" {
		fmt.Fprintf(os.Stderr, "cv: guarded job (submitted from inside the guard): commands run through %s\n", guardShell)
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
	leaseID, err := strconv.ParseInt(leaseStr, 10, 64)
	if err != nil {
		leaseID = 0
	}
	currentJobLease = leaseID
	if leaseID > 0 {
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
	stopBusy := startBusySampler(dir, token)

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
		// How it ended is written only into the directory of this launch:
		// one that now holds another job (the registry was replaced under
		// this process), or a later launch of this job, is not written to
		// and not read. The result names the job by the uid in the record
		// that names this launch's token.
		uid, attempt, ownErr := launchOwnsDir(dir, token)
		attempt = cmp.Or(currentJobAttempt, attempt)
		cancelled := false
		if ownErr != nil {
			// Said in the job's own log, which this process still has open.
			fmt.Fprintf(os.Stderr, "cv: job %s: how it ended (exit %d) is not written: %v\n", jobID, exitCode, ownErr)
		} else {
			// Cancelled in this launch: a marker that names another job or
			// another launch is not this one's. One that cannot be read is
			// left to say so, with no result beside it.
			mark, marked, markErr := readJobMark(dir)
			cancelled = marked && (markErr != nil || mark.UID == uid && (mark.Attempt == 0 || mark.Attempt == attempt))
			// Write the result before releasing the lease so the instant the
			// lease ends, any reader sees the terminal verdict rather than
			// "interrupted".
			if !cancelled {
				_ = writeJSONFile(filepath.Join(dir, "result"), &jobResult{ExitCode: exitCode, Finished: time.Now(),
					UID: uid, Attempt: attempt, LeaseID: leaseID})
			}
			// The job has ended: nothing resumes it on its own, so its
			// withheld environment is forgotten.
			removeJobSecrets(jobID)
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
	st.Impatience = readJobImpatience(dir)
	if st.Runner != "" {
		st.Leg = readRunnerLeg(dir)
	}
	stand, err := jobStandingIn(ledger, dir, st.ID)
	if err != nil {
		return nil, err
	}
	res := stand.Result
	switch st.State = stand.State; stand.State {
	case jobUnstarted:
		st.State = JobInterrupted
	case jobUnreadable:
		// Shown as interrupted, and said why. It is not resumed with the
		// interrupted jobs (resumeInterruptedProcesses): it may have run
		// to its end.
		st.State, st.Note, st.unreadable = JobInterrupted, stand.Why, stand.Why
	}
	switch st.State {
	case JobRunning:
		if reason := readCapacityWait(dir); reason != "" {
			st.Note = reason
		}
	case JobDone, JobFailed:
		st.ExitCode = res.ExitCode
		st.Finished = res.Finished
		if st.State == JobFailed {
			if note := starvedNote(st); note != "" {
				st.Note = note
			}
		}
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

// A jobStanding is where a job stands, and which launch of it that is true
// of. An ending (done, failed, cancelled) is always the ending of launch
// Attempt, and of no other.
type jobStanding struct {
	State   JobState
	Attempt int   // how many launches the ledger has for the job
	LeaseID int64 // the lease of the latest, 0 when there is none
	Result  jobResult
	// Why says what cannot be believed, for jobUnreadable.
	Why string
}

// standingTries is how many times jobStandingIn reads a job that is
// launched again while it is being read.
const standingTries = 5

// betweenStandingReads, when set by a test, runs after a job's files have
// been read and before the ledger is asked whether it was launched again.
var betweenStandingReads func(id string)

// jobStandingIn is the rule for where a job stands. Every reader of a
// job's state goes through here: the status commands, the waits, and the
// watch that cv-jobfacts publishes (jobwatch.go).
//
// What it reads is in two places, the ledger and the job's directory, and
// nothing makes one read of both. So the ledger is asked first which launch
// is the latest, then the files are read, then the ledger is asked again:
// if the job was launched in between, what was read may be half of each
// launch, and it is all read again. An error means the ledger could not be
// read, or the job would not stand still: it says nothing of the job.
//
// A result or a cancelled marker is an ending only with proof of whose it
// is (whoseEnding): the job, by the uid the ledger reserved its id with, and
// the launch, by its attempt and its lease, all of which it must name. And
// the record must say that the latest launch got as far as clearing the
// files of the one before (launchJobProcess does that, then writes the
// attempt). One that is there and does not carry that proof is jobUnreadable
// and never an ending: it names no job, another job, or a launch the ledger
// does not have. Only a job from before ids were reserved, which the ledger
// has no reservation for and whose record has no uid, may have an ending
// that names nothing.
//
// A result that is there and cannot be read is jobUnreadable, not
// interrupted: nobody saw the job stop without one. A job the ledger has no
// launch of is jobUnstarted, unless it is from before ids were reserved and
// its directory holds an ending and a record that agree, which is a registry
// older than its ledger.
func jobStandingIn(ledger *Ledger, dir, id string) (jobStanding, error) {
	pool := jobPool(id)
	number, err := strconv.ParseUint(id, 10, 63)
	if err != nil {
		return jobStanding{}, fmt.Errorf("invalid job id %q", id)
	}
	for range standingTries {
		before, err := ledger.jobLaunchState(pool)
		if err != nil {
			return jobStanding{}, err
		}
		if before.live {
			return jobStanding{State: JobRunning, Attempt: before.count, LeaseID: before.leaseID}, nil
		}
		// Asked before the files are read: a worker that is gone writes
		// nothing more, so "no result" below is final for this launch.
		alive := before.pid > 0 && before.token != "" && processHasToken(before.pid, before.token)
		var record struct {
			UID      string `json:"uid"`
			Attempts int    `json:"attempts"`
		}
		recordErr := readJSONFile(filepath.Join(dir, "job.json"), &record)
		mark, marked, markErr := readJobMark(dir)
		res, has, resErr := readJobResult(dir)
		// The reservation is read after the record: an id is reserved before
		// its record is written (startJobProcess), so a record that is there
		// is never ahead of its reservation.
		reservedUID, reserved, err := ledger.jobReservation(number)
		if err != nil {
			return jobStanding{}, err
		}
		if betweenStandingReads != nil {
			betweenStandingReads(id)
		}
		after, err := ledger.jobLaunchState(pool)
		if err != nil {
			return jobStanding{}, err
		}
		if after.generation() != before.generation() {
			continue
		}
		st := jobStanding{Attempt: before.count, LeaseID: before.leaseID}
		switch {
		case recordErr != nil:
			st.State, st.Why = jobUnreadable, "its record cannot be read"
			return st, nil
		case reserved && record.UID != reservedUID:
			// Another job's directory under this id: nothing in it says how
			// the job the ledger gave the id to stands.
			st.State, st.Why = jobUnreadable, "its record is not that of the job the ledger gave this id to"
			return st, nil
		case !reserved && record.UID != "":
			st.State, st.Why = jobUnreadable, "the ledger has no record of giving out its id"
			return st, nil
		}
		who := jobIdentity{uid: reservedUID, reserved: reserved, attempt: before.count, leaseID: before.leaseID}
		// Whether what is in the directory is the latest launch's. With no
		// launch in the ledger there is none to contradict it.
		cleared := before.count == 0 || record.Attempts == before.count
		markIs, markWhy := false, ""
		if marked && markErr == nil {
			markIs, markWhy = who.whoseEnding("cancelled marker", mark.UID, mark.Attempt, mark.LeaseID)
		}
		resIs, resWhy := false, ""
		if has && resErr == nil {
			resIs, resWhy = who.whoseEnding("result", res.UID, res.Attempt, res.LeaseID)
		}
		switch {
		case !cleared:
			// The files are an earlier launch's, whatever they say: the
			// latest launch has no ending.
			st.State = JobInterrupted
			if alive {
				st.State = JobRunning
			}
		case marked && markErr != nil:
			st.State, st.Why = jobUnreadable, markErr.Error()
		case marked && markWhy != "":
			st.State, st.Why = jobUnreadable, markWhy
		case marked && markIs:
			st.State = JobCancelled
		case has && resErr != nil:
			st.State, st.Why = jobUnreadable, resErr.Error()
		case has && resWhy != "":
			st.State, st.Why = jobUnreadable, resWhy
		case has && resIs:
			st.Result = res
			if st.State = JobDone; res.ExitCode != 0 {
				st.State = JobFailed
			}
		case alive:
			// Its lease lapsed while a loaded machine stalled it, but its
			// worker lives on and will reclaim the lease (🎯T28). Calling it
			// interrupted would notify too early and let a resume launch a
			// second copy.
			st.State = JobRunning
		case before.count == 0:
			st.State = jobUnstarted
		default:
			st.State = JobInterrupted
		}
		return st, nil
	}
	return jobStanding{}, fmt.Errorf("job %s was launched again at each of %d reads of it", id, standingTries)
}

// A jobIdentity is whose ending a reader is looking for: the job the ledger
// reserved the id for (uid; reserved is false for an id from before ids
// were reserved, which has none) and its latest launch.
type jobIdentity struct {
	uid      string
	reserved bool
	attempt  int
	leaseID  int64
}

// whoseEnding judges a result or a cancelled marker (what) that names job
// uid, launch attempt and lease leaseID. latest says it is the ending of
// the job's latest launch. why, when not empty, says that it is there and
// cannot be believed, so the job is unreadable; with neither, it is an
// earlier launch's, and says nothing of the latest.
//
// A job whose id the ledger reserved has a uid, and everything cv writes of
// how it ended names the uid, the attempt and the lease. Attempts and lease
// ids are small numbers that every ledger gives out again; the uid is what
// makes the three one launch of one job. So for such a job all three must
// be there and be the ledger's: a file without them was not written by the
// cv that ran the job, and one with another uid was written by another
// job's process.
//
// Only a job from before ids were reserved is read by the older rule, under
// which a result or marker may name nothing: there is no reservation for
// its id, and (checked by the caller) no uid in its record. cv gives no
// such job a uid, so a file that names one is not its own.
func (j jobIdentity) whoseEnding(what, uid string, attempt int, leaseID int64) (latest bool, why string) {
	if !j.reserved {
		if uid != "" {
			return false, "its " + what + " names a job, and the ledger has no record of giving out this id"
		}
		return (attempt == 0 || attempt == j.attempt) && (leaseID == 0 || j.leaseID == 0 || leaseID == j.leaseID), ""
	}
	switch {
	case uid == "" || attempt < 1 || leaseID < 1:
		return false, "its " + what + " does not say which job and which launch it is of"
	case uid != j.uid:
		return false, "its " + what + " is another job's"
	case attempt > j.attempt || attempt == j.attempt && leaseID != j.leaseID:
		return false, "its " + what + " names a launch the ledger does not have"
	}
	return attempt == j.attempt, ""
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
// token is the launch's: nothing is written into a directory that is no
// longer its own (launchOwnsDir).
func startBusySampler(dir, token string) func() {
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
				if _, _, err := launchOwnsDir(dir, token); err != nil {
					return
				}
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
// on that. An error means the ledger could not be asked, which is not the
// same as a worker that is gone.
func jobWorkerAlive(ledger *Ledger, id string) (bool, error) {
	launch, err := ledger.jobLaunchState(jobPool(id))
	if err != nil {
		return false, err
	}
	return launch.pid > 0 && launch.token != "" && processHasToken(launch.pid, launch.token), nil
}

// waitIsOver reports whether a wait can end with st: the job has ended
// and its worker is gone. A worker that could not be asked after is not
// known to be gone, and the wait goes on.
func waitIsOver(ledger *Ledger, id string, st *JobStatus) bool {
	switch st.State {
	case JobRunning:
		return false
	case JobInterrupted:
		alive, err := jobWorkerAlive(ledger, id)
		return err == nil && !alive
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
	if sweep {
		sweepJobSecrets(ledger, jobs)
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
	// The marker says which launch it cancels: the one holding the lease.
	launches, err := ledger.Launches(jobPool(id))
	if err != nil {
		return err
	}
	if err := writeJobMark(dir, job.UID, launches, holders[len(holders)-1].ID); err != nil {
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
	removeJobSecrets(id)
	return nil
}

// ResumeJob starts a job again from its stored description. A running job
// is refused; any other state is accepted, so a failed job can be retried.
//
// guarded says the caller is inside the guard (SubmitterGuarded): the
// job then runs under the guard from now on, whatever its record said.
//
// The job's record holds no secret values (secretenv.go). Those of a job
// that has ended are gone, and the job gets the caller's own values for
// the variables it is missing.
func ResumeJob(exe, id string, guarded bool) error {
	cmd, _, err := resumeJobProcessEnv(exe, id, false, guarded, os.Environ())
	if err != nil {
		return err
	}
	return cmd.Process.Release()
}

// ResumeInterrupted starts every interrupted job again and returns their
// ids alongside any errors from jobs that could not be resumed. A job
// another process resumes first is skipped. guarded is as for ResumeJob.
func ResumeInterrupted(exe string, guarded bool) ([]string, error) {
	cmds, resumeErr := resumeInterruptedProcesses(exe, guarded, os.Environ())
	var ids []string
	for _, c := range cmds {
		if err := c.cmd.Process.Release(); err != nil {
			resumeErr = errors.Join(resumeErr, fmt.Errorf("job %s: releasing process: %w", c.id, err))
		}
		ids = append(ids, c.id)
	}
	return ids, resumeErr
}

type resumedJob struct {
	id      string
	cmd     *exec.Cmd
	leaseID int64
}

// offered is the environment of whoever asked, as for resumeJobProcessEnv.
func resumeInterruptedProcesses(exe string, guarded bool, offered []string) ([]resumedJob, error) {
	jobs, err := ListJobs()
	if err != nil {
		return nil, err
	}
	var resumed []resumedJob
	var failures []error
	for _, j := range jobs {
		if j.State != JobInterrupted || j.unreadable != "" {
			continue
		}
		cmd, leaseID, err := resumeJobProcessEnv(exe, j.ID, true, guarded, offered)
		if errors.Is(err, errAttemptTaken) || errors.Is(err, errJobNotInterrupted) || errors.Is(err, errJobRunning) {
			continue
		}
		if err != nil {
			failures = append(failures, fmt.Errorf("job %s: %w", j.ID, err))
		}
		if cmd != nil {
			resumed = append(resumed, resumedJob{j.ID, cmd, leaseID})
		}
	}
	return resumed, errors.Join(failures...)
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
// guarded says who asked: a resume from inside the guard makes the job
// guarded, and the record keeps that for every later attempt. Nothing
// here, and nothing a requester can say, takes the mark off.
func resumeJobProcess(exe, id string, onlyInterrupted, guarded bool) (*exec.Cmd, int64, error) {
	return resumeJobProcessEnv(exe, id, onlyInterrupted, guarded, nil)
}

// resumeJobProcessEnv is resumeJobProcess for a resume somebody asked
// for: offered is that caller's environment, from which the job takes the
// withheld variables whose values are no longer kept (jobLaunchEnv).
func resumeJobProcessEnv(exe, id string, onlyInterrupted, guarded bool, offered []string) (*exec.Cmd, int64, error) {
	dir, err := jobDir(id)
	if err != nil {
		return nil, 0, err
	}
	lock, err := lockRecord(dir)
	if err != nil {
		return nil, 0, err
	}
	defer lock.Close()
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
	if onlyInterrupted && (st.State != JobInterrupted || st.unreadable != "") {
		return nil, 0, errJobNotInterrupted
	}
	job := st.Job
	job.Guarded = job.Guarded || guarded
	job.offeredEnv = offered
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
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	removeJobSecrets(id)
	return nil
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
