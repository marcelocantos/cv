// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

// Detached jobs: a cv run that belongs to no shell or agent session.
//
// There is no daemon. `cv --detach` starts a second cv process in its own
// session and returns; that process is the job. Everything anyone needs to
// know about it lives in one directory per job under JobsHome:
//
//	job.json   what to run: directory, arguments, environment
//	lock       held (flock) for as long as the job's process is alive
//	pid        the job's process id, which is also its process group
//	log        the job's stdout and stderr
//	result     the exit code, written by the job as it ends
//	cancelled  present once someone has cancelled the job
//
// The lock is what makes "is it running?" answerable without trusting a
// pid: the kernel releases it when the process dies, however it dies. A
// job with no lock holder and no result was interrupted, and can be run
// again from job.json. Running it again is safe because the build database
// already records the rules that finished.

package cv

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Job is the stored description of a detached run.
type Job struct {
	ID       string    `json:"id"`
	Dir      string    `json:"dir"`      // working directory the run starts in
	Args     []string  `json:"args"`     // cv arguments, without --detach
	Env      []string  `json:"env"`      // environment captured at --detach
	Created  time.Time `json:"created"`  // when --detach was called
	Attempts int       `json:"attempts"` // how many times the job has been started
}

// JobState is where a job stands, derived from its directory.
type JobState string

const (
	JobRunning     JobState = "running"
	JobDone        JobState = "done"        // exited 0
	JobFailed      JobState = "failed"      // exited non-zero
	JobCancelled   JobState = "cancelled"   // stopped by --cancel
	JobInterrupted JobState = "interrupted" // its process died without a result
)

// JobStatus is a Job together with its current state.
type JobStatus struct {
	Job
	State    JobState
	ExitCode int       // meaningful for JobDone and JobFailed
	Finished time.Time // zero unless the job wrote a result
}

// jobResult is what a job writes as it ends.
type jobResult struct {
	ExitCode int       `json:"exit_code"`
	Finished time.Time `json:"finished"`
}

const (
	jobDirEnv = "CV_JOB_DIR" // set for the job's own process, naming its directory
	jobLockFD = 3            // the inherited lock in the job's process

	// How long --cancel waits after SIGTERM before it sends SIGKILL.
	cancelGrace = 5 * time.Second
	// How often --follow and --cancel look again.
	jobPollInterval = 100 * time.Millisecond
)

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
	Exe  string   // cv binary to run; os.Executable() of the caller
	Dir  string   // working directory
	Args []string // cv arguments, without --detach
	Env  []string // environment for the run
}

// StartJob registers a new job and starts it. It returns once the job's
// process is running in its own session.
func StartJob(args *StartJobArgs) (*Job, error) {
	home, err := JobsHome()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(home, 0o700); err != nil {
		return nil, err
	}

	// Allocate the next id. Mkdir is the atomic step: two callers racing
	// for the same number cannot both create the directory.
	next := uint64(1)
	entries, err := os.ReadDir(home)
	if err != nil {
		return nil, err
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
			return nil, err
		}
		next++
	}

	job := &Job{
		ID:      strconv.FormatUint(next, 10),
		Dir:     args.Dir,
		Args:    args.Args,
		Env:     args.Env,
		Created: time.Now(),
	}
	if err := launchJob(args.Exe, dir, job); err != nil {
		os.RemoveAll(dir)
		return nil, err
	}
	return job, nil
}

// launchJob starts the job's process and records the attempt. The caller
// takes the lock before the process exists and hands it over, so there is
// no moment at which a started job looks like one that is not running.
func launchJob(exe, dir string, job *Job) error {
	lock, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lock.Close()
	held, err := tryLockFile(lock)
	if err != nil {
		return err
	}
	if !held {
		return fmt.Errorf("job %s is already running", job.ID)
	}

	// A fresh attempt starts without the previous attempt's verdict.
	os.Remove(filepath.Join(dir, "result"))
	os.Remove(filepath.Join(dir, "cancelled"))

	job.Attempts++
	if err := writeJSONFile(filepath.Join(dir, "job.json"), job); err != nil {
		return err
	}

	log, err := os.OpenFile(filepath.Join(dir, "log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer log.Close()
	if job.Attempts > 1 {
		fmt.Fprintf(log, "cv: job %s resumed (attempt %d)\n", job.ID, job.Attempts)
	}

	cmd := exec.Command(exe, job.Args...)
	cmd.Dir = job.Dir
	cmd.Env = append(append([]string{}, job.Env...), jobDirEnv+"="+dir)
	cmd.Stdout = log
	cmd.Stderr = log
	cmd.ExtraFiles = []*os.File{lock} // becomes jobLockFD in the job
	cmd.SysProcAttr = detachedProcAttr()
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("starting job: %w", err)
	}
	pid := cmd.Process.Pid
	// The job is now on its own; this process must not wait for it.
	if err := cmd.Process.Release(); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "pid"), []byte(strconv.Itoa(pid)+"\n"), 0o600)
}

// EnterJob is called by cv at startup. If this process is a detached job
// it returns a function that records the job's exit code; otherwise it
// returns nil. It removes the marker from the environment so that a recipe
// which itself runs cv is not mistaken for the job.
func EnterJob() (finish func(exitCode int)) {
	dir := os.Getenv(jobDirEnv)
	if dir == "" {
		return nil
	}
	os.Unsetenv(jobDirEnv)
	// Recipes must not inherit the lock: a process a recipe leaves behind
	// would otherwise keep the job looking alive.
	keepLockPrivate(jobLockFD)
	return func(exitCode int) {
		_ = writeJSONFile(filepath.Join(dir, "result"), &jobResult{ExitCode: exitCode, Finished: time.Now()})
	}
}

// JobStatusOf returns the job with the given id and its current state.
func JobStatusOf(id string) (*JobStatus, error) {
	dir, err := jobDir(id)
	if err != nil {
		return nil, err
	}
	return readJobStatus(dir)
}

func readJobStatus(dir string) (*JobStatus, error) {
	st := &JobStatus{}
	if err := readJSONFile(filepath.Join(dir, "job.json"), &st.Job); err != nil {
		return nil, err
	}
	running, err := jobIsRunning(dir)
	if err != nil {
		return nil, err
	}
	var res jobResult
	switch {
	case running:
		st.State = JobRunning
	case readJSONFile(filepath.Join(dir, "result"), &res) == nil:
		st.ExitCode = res.ExitCode
		st.Finished = res.Finished
		if res.ExitCode == 0 {
			st.State = JobDone
		} else {
			st.State = JobFailed
		}
	case fileExists(filepath.Join(dir, "cancelled")):
		st.State = JobCancelled
	default:
		st.State = JobInterrupted
	}
	return st, nil
}

// jobIsRunning reports whether some process holds the job's lock.
func jobIsRunning(dir string) (bool, error) {
	lock, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return false, err
	}
	defer lock.Close() // closing releases the lock if we got it
	held, err := tryLockFile(lock)
	return !held, err
}

// ListJobs returns every registered job, oldest first.
func ListJobs() ([]*JobStatus, error) {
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
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	var jobs []*JobStatus
	for _, n := range ids {
		st, err := readJobStatus(filepath.Join(home, strconv.FormatUint(n, 10)))
		if err != nil {
			continue // a directory still being created, or damaged
		}
		jobs = append(jobs, st)
	}
	return jobs, nil
}

// WaitJob blocks until the job is no longer running and returns its status.
func WaitJob(id string) (*JobStatus, error) {
	dir, err := jobDir(id)
	if err != nil {
		return nil, err
	}
	lock, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	err = waitLockFile(lock)
	lock.Close()
	if err != nil {
		return nil, err
	}
	return readJobStatus(dir)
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
	for {
		// Ask before reading: a job that stops between the two has
		// written everything it will, and this read collects it.
		running := false
		if follow {
			if running, err = jobIsRunning(dir); err != nil {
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
	running, err := jobIsRunning(dir)
	if err != nil {
		return err
	}
	if !running {
		return fmt.Errorf("job %s is not running", id)
	}
	data, err := os.ReadFile(filepath.Join(dir, "pid"))
	if err != nil {
		return fmt.Errorf("job %s has no recorded pid: %w", id, err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 1 {
		return fmt.Errorf("job %s has a damaged pid file", id)
	}
	if err := os.WriteFile(filepath.Join(dir, "cancelled"), nil, 0o600); err != nil {
		return err
	}

	// The job leads its own process group, which its recipes share.
	if err := signalJobGroup(pid, false); err != nil {
		return err
	}
	deadline := time.Now().Add(cancelGrace)
	for {
		if running, err = jobIsRunning(dir); err != nil || !running {
			return err
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(jobPollInterval)
	}
	if err := signalJobGroup(pid, true); err != nil {
		return err
	}
	_, err = WaitJob(id)
	return err
}

// ResumeJob starts a job again from its stored description. A running job
// is refused; any other state is accepted, so a failed job can be retried.
func ResumeJob(exe, id string) error {
	dir, err := jobDir(id)
	if err != nil {
		return err
	}
	var job Job
	if err := readJSONFile(filepath.Join(dir, "job.json"), &job); err != nil {
		return err
	}
	return launchJob(exe, dir, &job)
}

// RemoveJob deletes a job's record. A running job is refused.
func RemoveJob(id string) error {
	dir, err := jobDir(id)
	if err != nil {
		return err
	}
	running, err := jobIsRunning(dir)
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
