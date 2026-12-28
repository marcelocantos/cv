// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

// Thin, stateless, restart-safe daemon (`cv -daemon`).
//
// Like iTerm2's session restoration, control (cv -daemon) is separated from
// execution (detached cv worker processes). Workers run in their own
// session (Setsid: true), hold their own 30-second SQLite leases in
// ledger.db, write straight to their own log files, and release their
// leases + send their webhooks when done.
//
// Because all durable state lives in ledger.db and workers are detached:
//   - Submitting via cvd.sock detaches jobs from T3 Code threads and
//     caller cgroups/daemons.
//   - Upgrading or restarting `cv -daemon` (under launchd with
//     AbandonProcessGroup=true or systemd with KillMode=process) kills zero
//     running jobs; the new daemon opens ledger.db and sees every live job.
//   - Jobs spawned during this daemon's lifetime are reaped via cmd.Wait()
//     for zero zombies and instant crash/OOM webhook delivery; jobs
//     inherited across a daemon restart fall back to the 30-second lease.
//   - When no daemon is running (CI, Docker, tests), `cv -d` and `cv -wait`
//     fall back seamlessly to direct SQLite execution.

package cv

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

const (
	daemonSocketName = "cvd.sock"
	// How long a stopping daemon lets requests in flight finish. A start
	// request takes milliseconds; this bounds a stuck one.
	daemonDrainTimeout = 10 * time.Second
	defaultSweepPeriod = 2 * time.Second
	maxUnixSocketPath  = 96 // macOS sun_path is 104 bytes including NUL
)

// DaemonSocketPath returns the Unix socket path for cv -daemon under the
// current state home. If the state-home path exceeds Unix sun_path limits
// (common in nested test temp dirs on macOS), a deterministic short path
// under /tmp keyed by the state home hash is used.
func DaemonSocketPath() (string, error) {
	if explicit := os.Getenv("CV_DAEMON_SOCKET"); explicit != "" {
		return explicit, nil
	}
	jobs, err := JobsHome()
	if err != nil {
		return "", err
	}
	stateDir := filepath.Dir(jobs)
	candidate := filepath.Join(stateDir, daemonSocketName)
	if len(candidate) <= maxUnixSocketPath {
		return candidate, nil
	}
	sum := sha256.Sum256([]byte(stateDir))
	return filepath.Join("/tmp", "cvd-"+hex.EncodeToString(sum[:8])+".sock"), nil
}

// DaemonOptions configures RunDaemon.
type DaemonOptions struct {
	Exe           string        // cv binary for spawning workers; defaults to os.Executable()
	Version       string        // reported by /health
	ResumeOnStart bool          // resume interrupted jobs on startup
	SweepInterval time.Duration // periodic sweep of lapsed notices; default 2s

	// MCPAddr, when set, is a loopback address on which the daemon also
	// serves the read-only MCP interface (NewMCPHandler). If it cannot
	// listen there it says so and runs jobs without it.
	MCPAddr string

	// startHook, when set, runs in each start request before the job is
	// created. Tests use it to hold a request in flight.
	startHook func()
}

type daemonStartReq struct {
	Runner string            `json:"runner,omitempty"`
	Dir    string            `json:"dir"`
	Args   []string          `json:"args"`
	Env    []string          `json:"env"`
	Notify *NotifySpec       `json:"notify,omitempty"`
	Label  string            `json:"label,omitempty"`
	About  string            `json:"about,omitempty"`
	Meta   map[string]string `json:"meta,omitempty"`
	// Submission makes the start idempotent (StartJobArgs.Submission).
	Submission string `json:"submission,omitempty"`
	// Guarded marks a job submitted from inside the guard (guard.go).
	Guarded bool `json:"guarded,omitempty"`
	// Guard is the client's guardProtocol. A request without it comes
	// from a cv that cannot say Guarded, and is refused.
	Guard int `json:"guard,omitempty"`
}

type daemonResumeReq struct {
	IDs []string `json:"ids,omitempty"`
	// Guarded says the resume was asked for from inside the guard: every
	// job it starts is guarded from then on, whatever its record said.
	Guarded bool `json:"guarded,omitempty"`
	// Guard is the client's guardProtocol, as on a start.
	Guard int `json:"guard,omitempty"`
	// Env is the secret-looking part of the caller's environment
	// (SecretEnv). A job started again after it ended has lost its
	// withheld values, and takes from here the ones it names.
	Env []string `json:"env,omitempty"`
}

type daemonResumeResp struct {
	Resumed []string `json:"resumed"`
}

type daemonHealthResp struct {
	// Guard is guardProtocol in a cvd that keeps a submission's guarded
	// mark. One without it would run the job unguarded.
	Guard          int    `json:"guard,omitempty"`
	RunnerProtocol int    `json:"runner_protocol,omitempty"`
	OK             bool   `json:"ok"`
	PID            int    `json:"pid"`
	Version        string `json:"version"`
}

type daemonErrorResp struct {
	Error   string   `json:"error"`
	Resumed []string `json:"resumed,omitempty"`
}

type daemonState struct {
	exe     string
	version string
	ledger  *Ledger

	mu      sync.Mutex
	waiters map[string][]chan struct{} // closed when a managed worker exits

	startHook func() // DaemonOptions.startHook
}

func (d *daemonState) subscribe(jobID string) (chan struct{}, func()) {
	ch := make(chan struct{})
	d.mu.Lock()
	d.waiters[jobID] = append(d.waiters[jobID], ch)
	d.mu.Unlock()
	return ch, func() {
		d.mu.Lock()
		list := d.waiters[jobID]
		for i, c := range list {
			if c == ch {
				d.waiters[jobID] = append(list[:i], list[i+1:]...)
				break
			}
		}
		if len(d.waiters[jobID]) == 0 {
			delete(d.waiters, jobID)
		}
		d.mu.Unlock()
	}
}

func (d *daemonState) notifyExited(jobID string) {
	d.mu.Lock()
	list := d.waiters[jobID]
	delete(d.waiters, jobID)
	d.mu.Unlock()
	for _, ch := range list {
		close(ch)
	}
}

// reapWorker waits for a worker spawned by this daemon to exit. If the
// worker died abruptly without releasing its lease, MarkLapsed ends the
// lease immediately (0 ms instead of 30 s) and delivers its notice at once.
func (d *daemonState) reapWorker(jobID string, leaseID int64, cmd *exec.Cmd) {
	_ = cmd.Wait()
	_ = d.ledger.MarkLapsed(leaseID)
	d.ledger.DeliverJobNotice(jobID)
	d.notifyExited(jobID)
}

// RunDaemon starts the thin cv daemon on DaemonSocketPath() and serves
// until ctx is cancelled. Shutdown closes the socket cleanly without
// signalling any running detached workers.
func RunDaemon(ctx context.Context, opts *DaemonOptions) error {
	if opts == nil {
		opts = &DaemonOptions{}
	}
	exe := opts.Exe
	if exe == "" {
		var err error
		if exe, err = os.Executable(); err != nil {
			return err
		}
	}
	sweep := opts.SweepInterval
	if sweep <= 0 {
		sweep = defaultSweepPeriod
	}

	sockPath, err := DaemonSocketPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(sockPath), 0o700); err != nil {
		return err
	}
	// Refuse a second daemon if the existing socket answers /health;
	// otherwise remove the stale socket left by an earlier crash or reboot.
	if daemonHealthy(sockPath) {
		return fmt.Errorf("cv daemon is already running on %s", sockPath)
	}
	_ = os.Remove(sockPath)

	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		return fmt.Errorf("listening on %s: %w", sockPath, err)
	}
	_ = os.Chmod(sockPath, 0o600)
	defer func() {
		ln.Close()
		_ = os.Remove(sockPath)
	}()

	ledger, err := OpenLedger("")
	if err != nil {
		return err
	}
	defer ledger.Close()

	st := &daemonState{
		exe:     exe,
		version: opts.Version,
		ledger:  ledger,
		waiters: map[string][]chan struct{}{},

		startHook: opts.startHook,
	}

	if opts.ResumeOnStart {
		st.resumeInterrupted()
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/health", st.handleHealth)
	mux.HandleFunc("/jobs/start", st.handleStart)
	mux.HandleFunc("/jobs/resume", st.handleResume)
	mux.HandleFunc("/jobs/wait", st.handleWait)

	// Requests see reqCtx, which shutdown cancels: a long `cv -wait`
	// then returns at once (its client reads the ledger instead) rather
	// than holding up the drain below.
	reqCtx, cancelRequests := context.WithCancel(context.Background())
	defer cancelRequests()
	srv := &http.Server{
		Handler:     mux,
		BaseContext: func(net.Listener) context.Context { return reqCtx },
	}

	// Background sweep for notifications of workers inherited across a
	// daemon restart whose leases later lapse.
	sweepStop := make(chan struct{})
	go func() {
		t := time.NewTicker(sweep)
		defer t.Stop()
		for {
			select {
			case <-sweepStop:
				return
			case <-t.C:
				st.ledger.SweepJobNotices()
			}
		}
	}()
	defer close(sweepStop)

	if opts.MCPAddr != "" {
		if mcpLn, err := ListenMCP(opts.MCPAddr); err != nil {
			fmt.Fprintf(os.Stderr, "cv daemon: not serving MCP: %v\n", err)
		} else {
			mcpCtx, stopMCP := context.WithCancel(context.Background())
			mcpDone := make(chan struct{})
			go func() {
				defer close(mcpDone)
				if err := ServeMCP(mcpCtx, mcpLn, &MCPArgs{Version: opts.Version}); err != nil {
					fmt.Fprintf(os.Stderr, "cv daemon: MCP server stopped: %v\n", err)
				}
			}()
			defer func() { stopMCP(); <-mcpDone }()
		}
	}

	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.Serve(ln)
	}()

	select {
	case <-ctx.Done():
		// Stop accepting, then let requests in flight finish. A start
		// request cut off after it claimed its submission but before it
		// launched the worker leaves a job that nobody runs until the next
		// resume: the client's local retry finds the submission taken.
		// Workers are in their own sessions and are not touched.
		cancelRequests()
		drain, cancelDrain := context.WithTimeout(context.Background(), daemonDrainTimeout)
		defer cancelDrain()
		if err := srv.Shutdown(drain); err != nil {
			_ = srv.Close()
		}
		return nil
	case err := <-errCh:
		if errors.Is(err, net.ErrClosed) || errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}

func (d *daemonState) resumeInterrupted() {
	// cvd's own resume: each job as its record says.
	resumed, err := resumeInterruptedProcesses(d.exe, false, nil)
	for _, r := range resumed {
		go d.reapWorker(r.id, r.leaseID, r.cmd)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "cv: resuming interrupted jobs: %v\n", err)
	}
}

func (d *daemonState) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeDaemonJSON(w, http.StatusOK, daemonHealthResp{
		Guard:          guardProtocol,
		RunnerProtocol: runnerProtocol,
		OK:             true,
		PID:            os.Getpid(),
		Version:        d.version,
	})
}

func (d *daemonState) handleStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeDaemonJSON(w, http.StatusMethodNotAllowed, daemonErrorResp{Error: "method not allowed"})
		return
	}
	var req daemonStartReq
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&req); err != nil {
		writeDaemonJSON(w, http.StatusBadRequest, daemonErrorResp{Error: err.Error()})
		return
	}
	if req.Guard != guardProtocol {
		writeDaemonJSON(w, http.StatusUpgradeRequired, daemonErrorResp{Error: errProtocol(req.Guard)})
		return
	}
	if err := ValidateJobAbout(req.About); err != nil {
		writeDaemonJSON(w, http.StatusBadRequest, daemonErrorResp{Error: err.Error()})
		return
	}
	if err := ValidateJobMeta(req.Meta); err != nil {
		writeDaemonJSON(w, http.StatusBadRequest, daemonErrorResp{Error: err.Error()})
		return
	}
	if d.startHook != nil {
		d.startHook()
	}
	job, cmd, leaseID, err := startJobProcess(&StartJobArgs{
		Exe:    d.exe,
		Runner: req.Runner,
		Dir:    req.Dir,
		Args:   req.Args,
		Env:    req.Env,
		Notify: req.Notify,
		Label:  req.Label,
		About:  req.About,
		Meta:   req.Meta,

		Submission: req.Submission,
		Guarded:    req.Guarded,
	})
	if err != nil {
		writeDaemonJSON(w, http.StatusInternalServerError, daemonErrorResp{Error: err.Error()})
		return
	}
	if cmd != nil { // nil: a start of the same submission launched it already
		go d.reapWorker(job.ID, leaseID, cmd)
	}
	writeDaemonJSON(w, http.StatusOK, job)
}

func (d *daemonState) handleResume(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeDaemonJSON(w, http.StatusMethodNotAllowed, daemonErrorResp{Error: "method not allowed"})
		return
	}
	var req daemonResumeReq
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeDaemonJSON(w, http.StatusBadRequest, daemonErrorResp{Error: err.Error()})
		return
	}
	if req.Guard != guardProtocol {
		writeDaemonJSON(w, http.StatusUpgradeRequired, daemonErrorResp{Error: errProtocol(req.Guard)})
		return
	}
	resumed := make([]string, 0, len(req.IDs))
	if len(req.IDs) == 0 {
		started, err := resumeInterruptedProcesses(d.exe, req.Guarded, req.Env)
		for _, r := range started {
			go d.reapWorker(r.id, r.leaseID, r.cmd)
			resumed = append(resumed, r.id)
		}
		if err != nil {
			writeDaemonJSON(w, http.StatusInternalServerError, daemonErrorResp{Error: err.Error(), Resumed: resumed})
			return
		}
		writeDaemonJSON(w, http.StatusOK, daemonResumeResp{Resumed: resumed})
		return
	}
	for _, id := range req.IDs {
		cmd, leaseID, err := resumeJobProcessEnv(d.exe, id, false, req.Guarded, req.Env)
		if err != nil {
			writeDaemonJSON(w, http.StatusInternalServerError, daemonErrorResp{Error: err.Error(), Resumed: resumed})
			return
		}
		go d.reapWorker(id, leaseID, cmd)
		resumed = append(resumed, id)
	}
	writeDaemonJSON(w, http.StatusOK, daemonResumeResp{Resumed: resumed})
}

func (d *daemonState) handleWait(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	dir, err := jobDir(id)
	if err != nil {
		writeDaemonJSON(w, http.StatusNotFound, daemonErrorResp{Error: err.Error()})
		return
	}
	exited, unsub := d.subscribe(id)
	defer unsub()

	ticker := time.NewTicker(jobPollInterval)
	defer ticker.Stop()
	for {
		running, err := jobStillRunning(d.ledger, id)
		if err != nil {
			writeDaemonJSON(w, http.StatusInternalServerError, daemonErrorResp{Error: err.Error()})
			return
		}
		if !running {
			st, err := readJobStatusWithLedger(d.ledger, dir)
			switch {
			case isBusy(err):
				// Not known yet: read it again on the next tick.
			case err != nil:
				writeDaemonJSON(w, http.StatusInternalServerError, daemonErrorResp{Error: err.Error()})
				return
			case waitIsOver(d.ledger, id, st):
				d.ledger.DeliverJobNotice(id)
				writeDaemonJSON(w, http.StatusOK, st)
				return
			}
		}
		select {
		case <-r.Context().Done():
			return
		case <-exited:
			// Worker exited; loop once to read final status.
			exited = nil
		case <-ticker.C:
		}
	}
}

func writeDaemonJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func daemonHTTPClient(sockPath string, timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var dialer net.Dialer
				return dialer.DialContext(ctx, "unix", sockPath)
			},
		},
	}
}

func daemonHealthy(sockPath string) bool {
	if _, err := os.Stat(sockPath); err != nil {
		return false
	}
	client := daemonHTTPClient(sockPath, 2*time.Second)
	resp, err := client.Get("http://cvd/health")
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	var h daemonHealthResp
	return json.NewDecoder(resp.Body).Decode(&h) == nil && h.OK
}

// isDaemonUnavailable reports whether err means no daemon is listening on
// the socket (so the CLI should fall back to direct SQLite execution).
func isDaemonUnavailable(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, os.ErrNotExist) ||
		errors.Is(err, syscall.ENOENT) ||
		errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF)
}

// daemonStartTimeout bounds how long cv waits for cvd to answer a start.
var daemonStartTimeout = 15 * time.Second

// TryDaemonStartJob submits a detached job to cv -daemon if one is running.
// ok is false when no daemon is reachable so the caller can fall back to
// local StartJob.
func TryDaemonStartJob(args *StartJobArgs) (job *Job, ok bool, err error) {
	sockPath, err := DaemonSocketPath()
	if err != nil {
		return nil, false, nil
	}
	if _, err := os.Stat(sockPath); err != nil {
		return nil, false, nil
	}
	if args.Guarded {
		// A cvd that does not know the mark would drop it and run the job
		// outside any guard. Ask first; a cvd that does not answer is
		// treated as absent, and the job then starts from this process,
		// inside the sandbox it was submitted from.
		client := daemonHTTPClient(sockPath, daemonStartTimeout)
		resp, err := client.Get("http://cvd/health")
		if err != nil {
			return nil, false, nil
		}
		var health daemonHealthResp
		err = json.NewDecoder(resp.Body).Decode(&health)
		resp.Body.Close()
		if err != nil || resp.StatusCode != http.StatusOK || health.Guard != guardProtocol {
			return nil, true, errors.New("this job was submitted from inside the guard and must run guarded, which needs an updated cvd (svc restart cvd). Nothing was started")
		}
	}
	if args.Runner != "" {
		client := daemonHTTPClient(sockPath, daemonStartTimeout)
		resp, err := client.Get("http://cvd/health")
		if err != nil {
			return nil, false, nil
		}
		var health daemonHealthResp
		err = json.NewDecoder(resp.Body).Decode(&health)
		resp.Body.Close()
		if err != nil || resp.StatusCode != http.StatusOK || health.RunnerProtocol != runnerProtocol {
			return nil, true, errors.New("runner placement needs an updated cvd")
		}
	}
	body, err := json.Marshal(daemonStartReq{
		Runner: args.Runner,
		Dir:    args.Dir,
		Args:   args.Args,
		Env:    args.Env,
		Notify: args.Notify,
		Label:  args.Label,
		About:  args.About,
		Meta:   args.Meta,

		Submission: args.Submission,
		Guarded:    args.Guarded,
		Guard:      guardProtocol,
	})
	if err != nil {
		return nil, false, err
	}
	client := daemonHTTPClient(sockPath, daemonStartTimeout)
	resp, err := client.Post("http://cvd/jobs/start", "application/json", bytes.NewReader(body))
	if err != nil {
		// A request cvd may have received but did not answer in time (a
		// heavily loaded machine) is started locally under the same
		// submission key, which makes the two one job (🎯T26).
		if args.Runner != "" {
			// Health established a compatible daemon before submission. If
			// its answer was lost, the same key recovers its launch.
			job, err := StartJob(args)
			return job, true, err
		}
		if isDaemonUnavailable(err) || args.Submission != "" {
			return nil, false, nil
		}
		return nil, true, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		var er daemonErrorResp
		_ = json.NewDecoder(resp.Body).Decode(&er)
		if er.Error == "" {
			er.Error = fmt.Sprintf("daemon returned HTTP %d", resp.StatusCode)
		}
		return nil, true, errors.New(er.Error)
	}
	var j Job
	if err := json.NewDecoder(resp.Body).Decode(&j); err != nil {
		return nil, true, err
	}
	return &j, true, nil
}

// TryDaemonResumeJobs asks cv -daemon to resume interrupted jobs (or ids)
// if a daemon is running. guarded says the caller is inside the guard:
// the jobs it resumes then run under the guard, whatever their records
// say.
func TryDaemonResumeJobs(ids []string, guarded bool) (resumed []string, ok bool, err error) {
	sockPath, err := DaemonSocketPath()
	if err != nil {
		return nil, false, nil
	}
	if _, err := os.Stat(sockPath); err != nil {
		return nil, false, nil
	}
	if guarded {
		// A cvd from before this would not read the caller's state and
		// would resume the job as its record says, outside any guard. As
		// for a start: ask first, and a cvd that does not answer is
		// treated as absent.
		client := daemonHTTPClient(sockPath, daemonStartTimeout)
		resp, err := client.Get("http://cvd/health")
		if err != nil {
			return nil, false, nil
		}
		var health daemonHealthResp
		err = json.NewDecoder(resp.Body).Decode(&health)
		resp.Body.Close()
		if err != nil || resp.StatusCode != http.StatusOK || health.Guard != guardProtocol {
			return nil, true, errors.New("this resume was asked for from inside the guard, so the jobs must run guarded, which needs an updated cvd (svc restart cvd). Nothing was started")
		}
	}
	body, err := json.Marshal(daemonResumeReq{IDs: ids, Guarded: guarded, Guard: guardProtocol, Env: SecretEnv(os.Environ())})
	if err != nil {
		return nil, false, err
	}
	client := daemonHTTPClient(sockPath, 15*time.Second)
	resp, err := client.Post("http://cvd/jobs/resume", "application/json", bytes.NewReader(body))
	if err != nil {
		if isDaemonUnavailable(err) {
			return nil, false, nil
		}
		return nil, true, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		var er daemonErrorResp
		_ = json.NewDecoder(resp.Body).Decode(&er)
		if er.Error == "" {
			er.Error = fmt.Sprintf("daemon returned HTTP %d", resp.StatusCode)
		}
		return er.Resumed, true, errors.New(er.Error)
	}
	var r daemonResumeResp
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		return nil, true, err
	}
	return r.Resumed, true, nil
}

// tryDaemonWaitJob waits for job id via cv -daemon if one is running. If
// the daemon is absent or restarts mid-wait, ok is false so WaitJob falls
// back transparently to polling ledger.db.
func tryDaemonWaitJob(id string) (st *JobStatus, ok bool, err error) {
	sockPath, err := DaemonSocketPath()
	if err != nil {
		return nil, false, nil
	}
	if _, err := os.Stat(sockPath); err != nil {
		return nil, false, nil
	}
	client := daemonHTTPClient(sockPath, 0) // no timeout; blocks until job ends
	resp, err := client.Get("http://cvd/jobs/wait?id=" + url.QueryEscape(id))
	if err != nil {
		// Daemon not running, or restarted mid-wait: fall back to ledger.db.
		return nil, false, nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		var er daemonErrorResp
		_ = json.NewDecoder(resp.Body).Decode(&er)
		if er.Error == "" {
			return nil, false, nil
		}
		return nil, true, errors.New(er.Error)
	}
	var status JobStatus
	if err := json.NewDecoder(resp.Body).Decode(&status); err != nil {
		return nil, false, nil
	}
	return &status, true, nil
}
