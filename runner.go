// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// runnerWait and runnerLockWait bound waits on a runner; tests shorten them.
var (
	runnerWait = 10 * time.Minute
	// A workspace lock is held only while one request is served.
	runnerLockWait = 10 * time.Minute
	// Everything a runner sends into a job's log counts toward this.
	runnerLogCap int64 = 100 << 20
)

const (
	runnerPoll       = time.Second
	runnerRetry      = 3 * time.Second
	runnerCancelWait = 15 * time.Second
	runnerProtocol   = 1
	maxRunnerFrame   = 64 << 20
	runnerCancelFile = "runner-cancel"
	runnerLegFile    = "runner-leg.json"
	// Past the end of any log: for requests that want the state only.
	runnerSkipLog = math.MaxInt64 / 2
)

type runnerConfig struct {
	Destination string   `json:"destination"`
	Command     string   `json:"command"`
	Projects    []string `json:"projects"`
}

// RunnerLeg is the public part of a detached job's remote execution record.
type RunnerLeg struct {
	State            string        `json:"state"`
	Snapshot         string        `json:"snapshot,omitempty"`
	SyncBytes        int64         `json:"sync_bytes"`
	SyncSeconds      float64       `json:"sync_seconds"`
	CoordinatorCPU   time.Duration `json:"coordinator_cpu_ns,omitempty"`
	LastContact      time.Time     `json:"last_contact,omitempty"`
	UnreachableSince time.Time     `json:"unreachable_since,omitzero"`
}

type runnerRecord struct {
	RunnerLeg
	Offset      int64  `json:"offset"`
	Binding     string `json:"binding"`
	Accepted    bool   `json:"accepted"`
	Started     bool   `json:"start_sent,omitempty"`
	Destination string `json:"destination,omitempty"`
	Command     string `json:"command,omitempty"`
	Project     string `json:"project,omitempty"`
	LogBytes    int64  `json:"log_bytes,omitempty"`
	LogCut      bool   `json:"log_cut,omitempty"`
}

func readRunnerLeg(dir string) *RunnerLeg {
	var rec runnerRecord
	if readJSONFile(filepath.Join(dir, runnerLegFile), &rec) != nil {
		return nil
	}
	rec.State = escapeRunnerText(rec.State)
	return &rec.RunnerLeg
}

func requestRunnerCancel(ctx context.Context, id, dir string) error {
	ledger, err := OpenLedger("")
	if err != nil {
		return err
	}
	st, err := readJobStatusWithLedger(ledger, dir)
	ledger.Close()
	if err != nil {
		return err
	}
	if st.State != JobRunning {
		return fmt.Errorf("job %s is not running", id)
	}
	if err := os.WriteFile(filepath.Join(dir, runnerCancelFile), nil, 0o600); err != nil {
		return err
	}
	stRunner := st.Runner
	st, err = waitJobLedger(ctx, id)
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("cancellation of job %s is still pending on runner %s after %s", id, stRunner, runnerCancelWait)
	}
	if err != nil {
		return err
	}
	if st.State != JobCancelled {
		return fmt.Errorf("runner %s did not confirm cancellation of job %s (%s)", st.Runner, id, st.State)
	}
	return nil
}

// CheckRunnerGrant validates placement before the coordinator connects.
func CheckRunnerGrant(name, dir string) error {
	_, _, err := grantedRunner(name, dir)
	return err
}

func grantedRunner(name, dir string) (runnerConfig, string, error) {
	var runner runnerConfig
	pools, err := PoolsFile()
	if err != nil {
		return runner, "", err
	}
	file := filepath.Join(filepath.Dir(pools), "runners.json")
	f, err := os.Open(file)
	if err != nil {
		return runner, "", err
	}
	defer f.Close()
	var runners map[string]runnerConfig
	dec := json.NewDecoder(f)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&runners); err != nil {
		return runner, "", fmt.Errorf("%s: %w", file, err)
	}
	runner, ok := runners[name]
	if !ok || !validPoolName(name) {
		return runner, "", fmt.Errorf("unknown runner %q in %s", name, file)
	}
	if runner.Destination == "" || strings.HasPrefix(runner.Destination, "-") ||
		strings.ContainsAny(runner.Destination, " \t\r\n\x00") || strings.TrimSpace(runner.Command) == "" {
		return runner, "", fmt.Errorf("runner %q needs an SSH destination and command", name)
	}
	dir, err = filepath.Abs(dir)
	if err == nil {
		dir, err = filepath.EvalSymlinks(dir)
	}
	if err != nil {
		return runner, "", err
	}
	for _, project := range runner.Projects {
		// Grants name physical directories. Neither patterns nor a project
		// symlink broaden a grant to a different checkout.
		if filepath.IsAbs(project) && filepath.Clean(project) == dir {
			return runner, dir, nil
		}
	}
	return runner, "", fmt.Errorf("runner %q has no grant for %s", name, dir)
}

type runnerRequest struct {
	Version    int       `json:"version"`
	Submission string    `json:"submission"`
	Project    string    `json:"project"`
	Action     string    `json:"action"`
	Offset     int64     `json:"offset,omitempty"`
	Args       []string  `json:"args,omitempty"`
	Snapshot   *Snapshot `json:"snapshot,omitempty"`
}

type runnerReply struct {
	Need        []string `json:"need,omitempty"`
	Error       string   `json:"error,omitempty"`
	Busy        bool     `json:"busy,omitempty"`
	Locked      bool     `json:"locked,omitempty"` // Busy because a request holds the workspace
	Reclaimed   bool     `json:"reclaimed,omitempty"`
	State       JobState `json:"state,omitempty"`
	Exit        int      `json:"exit,omitempty"`
	SyncBytes   int64    `json:"sync_bytes,omitempty"`
	SyncSeconds float64  `json:"sync_seconds,omitempty"`
	Log         []byte   `json:"log,omitempty"`
}

var errRunnerReply = errors.New("invalid runner reply")

func (reply *runnerReply) UnmarshalJSON(data []byte) error {
	type wireReply runnerReply
	if err := json.Unmarshal(data, (*wireReply)(reply)); err != nil {
		return fmt.Errorf("%w: %v", errRunnerReply, err)
	}
	switch reply.State {
	case "", JobRunning, JobCancelled, JobInterrupted:
	case JobDone:
		reply.Exit = 0
	case JobFailed:
		if reply.Exit < 1 || reply.Exit > 255 {
			reply.Exit = 1
		}
	default:
		return fmt.Errorf("%w: unknown job state %.64q", errRunnerReply, reply.State)
	}
	if reply.SyncBytes < 0 || reply.SyncSeconds < 0 {
		return fmt.Errorf("%w: negative sync measurement", errRunnerReply)
	}
	reply.Error = reply.Error[:min(len(reply.Error), maxRunnerMessage)]
	if len(reply.Log) > runnerLogChunk {
		return fmt.Errorf("%w: log chunk is %d bytes, maximum is %d", errRunnerReply, len(reply.Log), runnerLogChunk)
	}
	return nil
}

func escapeRunnerText(s string) string {
	quoted := strconv.QuoteToGraphic(s)
	return quoted[1 : len(quoted)-1]
}

func sendRunnerFrame(w io.Writer, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if len(data) > maxRunnerFrame {
		return errors.New("runner frame is too large")
	}
	if err := binary.Write(w, binary.BigEndian, uint32(len(data))); err != nil {
		return err
	}
	_, err = w.Write(data)
	return err
}

func readRunnerFrame(r io.Reader, value any) error {
	var size uint32
	if err := binary.Read(r, binary.BigEndian, &size); err != nil {
		return err
	}
	if size == 0 || size > maxRunnerFrame {
		return errors.New("invalid runner frame size")
	}
	data := make([]byte, size)
	if _, err := io.ReadFull(r, data); err != nil {
		return err
	}
	return json.Unmarshal(data, value)
}

// RunRunnerLeg supervises one remote job inside the ordinary local detached
// job. Every connection starts by looking up the same submission on the runner.
// inputs is what the goal declares it reads (Graph.DeclaredInputs): besides
// what git tracks, it is all the snapshot may carry.
func RunRunnerLeg(name, dir string, args, inputs []string) (_ int, legErr error) {
	if guardShell != "" {
		return 1, errRunnerGuarded
	}
	job, err := jobDir(CurrentJobID())
	if err != nil {
		return 1, err
	}
	var local Job
	if err := readJSONFile(filepath.Join(job, "job.json"), &local); err != nil {
		return 1, err
	}
	if local.Submission == "" {
		return 1, errors.New("runner job has no submission key")
	}
	var rec runnerRecord
	recordPath := filepath.Join(job, runnerLegFile)
	if err := readJSONFile(recordPath, &rec); err != nil && !errors.Is(err, os.ErrNotExist) {
		return 1, err
	}
	runner, project, grantErr := grantedRunner(name, dir)
	previous := runnerConfig{Destination: rec.Destination, Command: rec.Command}
	if project == "" { // A removed grant still leaves an existing job to cancel.
		project = local.Dir
	}
	req := runnerRequest{Version: runnerProtocol, Project: hashString(project), Submission: hashString(local.Submission)}
	cleanupReq := req
	if rec.Project != "" {
		cleanupReq.Project = rec.Project
	}
	defer func() {
		if legErr == nil || !(rec.Started || rec.Accepted) {
			return
		}
		if previous.Destination == "" {
			fmt.Fprintf(os.Stderr, "cv: runner %s: previous connection details unavailable for cancellation\n", name)
			return
		}
		if err := cancelRunnerLeg(previous, cleanupReq); err != nil {
			legErr = errors.Join(legErr, fmt.Errorf("runner %s: remote cancellation unconfirmed: %w", name, err))
		} else {
			fmt.Fprintf(os.Stderr, "cv: runner %s confirmed the remote job is no longer running\n", name)
		}
	}()
	if grantErr != nil {
		return 1, grantErr
	}
	var snapshot *Snapshot
	binding := hashString(project + "\x00" + runner.Destination + "\x00" + runner.Command)
	if rec.Binding != "" && rec.Binding != binding {
		return 1, fmt.Errorf("runner %s has changed since the job started", name)
	}
	if rec.Binding == "" {
		fmt.Fprintf(os.Stderr, "cv: running on runner %s\n", name)
	}
	previous, cleanupReq = runner, req
	rec.Binding, rec.Destination, rec.Command, rec.Project = binding, runner.Destination, runner.Command, req.Project
	var unreachable time.Time
	rec.State = "connecting"
	said := ""
	for {
		if abandonedBeforeStart(job, &rec) {
			return cancelledLeg(job, recordPath, &rec)
		}
		if err := writeJSONFile(recordPath, &rec); err != nil {
			return 1, err
		}
		reply, failure, err := talkToRunner(runner, project, job, args, inputs, req, &rec, &snapshot, func() error {
			unreachable = time.Time{}
			rec.UnreachableSince = time.Time{}
			return writeJSONFile(recordPath, &rec)
		}, unreachable)
		if failure {
			rec.State = "failed"
			if saveErr := writeJSONFile(recordPath, &rec); saveErr != nil {
				err = errors.Join(err, saveErr)
			}
			return 1, fmt.Errorf("runner %s: %w", name, err)
		}
		if err == nil {
			rec.State = string(reply.State)
			if cpu, err := treeCPU(os.Getpid()); err == nil {
				rec.CoordinatorCPU = cpu
			}
			if err := writeJSONFile(recordPath, &rec); err != nil {
				return 1, err
			}
			if reply.State == JobCancelled {
				return 130, os.WriteFile(filepath.Join(job, "cancelled"), nil, 0o600)
			}
			if reply.State == JobInterrupted {
				return 1, fmt.Errorf("runner %s: its detached job was interrupted", name)
			}
			return reply.Exit, nil
		}
		if msg := err.Error(); msg != said {
			// Say why now, not ten minutes from now.
			said = msg
			if keepErr := rec.keep(os.Stdout, fmt.Appendf(nil, "cv: runner %s: connection failed, retrying for up to %s: %s\n", name, runnerWait, msg)); keepErr != nil {
				return 1, keepErr
			}
		}
		if unreachable.IsZero() {
			unreachable = time.Now()
		}
		remaining := runnerWait - time.Since(unreachable)
		if remaining <= 0 {
			rec.State = "runner-lost"
			if saveErr := writeJSONFile(recordPath, &rec); saveErr != nil {
				return 1, saveErr
			}
			return 1, fmt.Errorf("runner %s unreachable for %s: %w", name, runnerWait, err)
		}
		rec.State = "unreachable"
		rec.UnreachableSince = unreachable
		if fileExists(filepath.Join(job, runnerCancelFile)) {
			rec.State = "cancel pending; runner unreachable"
		}
		if err := writeJSONFile(recordPath, &rec); err != nil {
			return 1, err
		}
		time.Sleep(min(runnerRetry, remaining))
	}
}

// A leg no start was ever sent for is cancelled by this side alone: there is
// nothing on the runner to confirm, whether it is busy or unreachable.
func abandonedBeforeStart(job string, rec *runnerRecord) bool {
	return !rec.Started && !rec.Accepted && fileExists(filepath.Join(job, runnerCancelFile))
}

func cancelledLeg(job, recordPath string, rec *runnerRecord) (int, error) {
	rec.State = string(JobCancelled)
	if err := writeJSONFile(recordPath, rec); err != nil {
		return 1, err
	}
	return 130, os.WriteFile(filepath.Join(job, "cancelled"), nil, 0o600)
}

// Tests link the CLI fixture with a private stand-in for this fixed path.
var runnerSSHPath = "/usr/bin/ssh"

func runnerSSH(ctx context.Context, runner runnerConfig) *exec.Cmd {
	cmd := exec.CommandContext(ctx, runnerSSHPath, "-T", "-S", "none", "-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=yes",
		"-o", "ForwardAgent=no", "-o", "ForwardX11=no", "-o", "ClearAllForwardings=yes", "-o", "PermitLocalCommand=no",
		"-o", "ConnectTimeout=8", "-o", "ServerAliveInterval=5", "-o", "ServerAliveCountMax=2", "--", runner.Destination, runner.Command)
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + os.Getenv("HOME")}
	if sock := os.Getenv("SSH_AUTH_SOCK"); sock != "" {
		cmd.Env = append(cmd.Env, "SSH_AUTH_SOCK="+sock)
	}
	return cmd
}

// runnerConn is one SSH connection to a runner. It keeps what ssh and the far
// end printed, so that a failure can say why.
type runnerConn struct {
	cmd          *exec.Cmd
	in           io.WriteCloser
	out          io.ReadCloser
	stdout, errs capture
	heard        bool // a reply arrived: stdout is the protocol, not a message
}

func dialRunner(ctx context.Context, runner runnerConfig) (*runnerConn, error) {
	c := &runnerConn{cmd: runnerSSH(ctx, runner)}
	c.cmd.Stderr = &c.errs
	c.cmd.WaitDelay = 2 * time.Second
	var err error
	if c.in, err = c.cmd.StdinPipe(); err != nil {
		return nil, err
	}
	if c.out, err = c.cmd.StdoutPipe(); err != nil {
		c.in.Close()
		return nil, err
	}
	return c, c.cmd.Start()
}

func (c *runnerConn) receive(reply *runnerReply) error {
	*reply = runnerReply{}
	var r io.Reader = c.out
	if !c.heard {
		r = io.TeeReader(c.out, &c.stdout)
	}
	err := readRunnerFrame(r, reply)
	c.heard = c.heard || err == nil
	return err
}

// close ends the connection and adds what was printed to err.
func (c *runnerConn) close(err error) error {
	if err != nil && !c.heard {
		stop := time.AfterFunc(time.Second, func() { _ = c.out.Close() })
		_, _ = io.CopyN(&c.stdout, c.out, maxRunnerMessage)
		stop.Stop()
	}
	_ = c.cmd.Process.Kill()
	_ = c.cmd.Wait()
	if err == nil {
		return nil
	}
	if text := c.stdout.line(); !c.heard && text != "" {
		err = fmt.Errorf("%w; runner said: %s", err, text)
	}
	if text := c.errs.line(); text != "" {
		err = fmt.Errorf("%w; ssh said: %s", err, text)
	}
	return err
}

func cancelRunnerLeg(runner runnerConfig, req runnerRequest) (err error) {
	ctx, cancel := context.WithTimeout(context.Background(), runnerCancelWait)
	defer cancel()
	c, err := dialRunner(ctx, runner)
	if err != nil {
		return err
	}
	defer func() { err = c.close(err) }()
	// Only the state is wanted. Reading the log here would make the answer
	// wait on its size.
	req.Action, req.Offset = "cancel", runnerSkipLog
	for {
		if err := sendRunnerFrame(c.in, &req); err != nil {
			return err
		}
		var reply runnerReply
		if err := c.receive(&reply); err != nil {
			return err
		}
		if reply.Error != "" {
			return fmt.Errorf("runner replied %q", reply.Error)
		}
		if !reply.Busy && reply.State != JobRunning {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(runnerPoll):
		}
	}
}

// talkToRunner holds one connection until the job ends or the connection
// fails. Each of its waits is bounded: a reply by the watchdog, a held lock by
// runnerLockWait, a queue for the workspace by the reservation's lease, and
// all of them by cancellation.
func talkToRunner(runner runnerConfig, project, job string, args, inputs []string, req runnerRequest, rec *runnerRecord, snapshot **Snapshot, save func() error, unreachable time.Time) (reply runnerReply, failure bool, err error) {
	c, err := dialRunner(context.Background(), runner)
	if err != nil {
		return reply, false, err
	}
	defer func() { err = c.close(err) }()
	cmd, in := c.cmd, c.in
	var lockedSince time.Time
	// Each exchange must make progress. This also bounds a live SSH
	// connection whose WSL process is wedged and answers no requests.
	firstWait := 30 * time.Second
	if !unreachable.IsZero() {
		// The last attempt still gets long enough for ssh to connect or
		// say why not (ConnectTimeout is 8 s).
		firstWait = min(firstWait, max(10*time.Second, runnerWait-time.Since(unreachable)))
	}
	watchdog := time.AfterFunc(firstWait, func() { _ = cmd.Process.Kill() })
	defer watchdog.Stop()
	for {
		req.Action, req.Args, req.Snapshot = "status", nil, nil
		if fileExists(filepath.Join(job, runnerCancelFile)) {
			req.Action = "cancel"
		}
		req.Offset = rec.Offset
		if rec.LogCut {
			req.Offset = runnerSkipLog
		}
		if abandonedBeforeStart(job, rec) {
			return runnerReply{State: JobCancelled}, false, nil
		}
		if err := sendRunnerFrame(in, &req); err != nil {
			return reply, false, err
		}
		if err := c.receive(&reply); err != nil {
			return reply, errors.Is(err, errRunnerReply), err
		}
		if reply.Error != "" {
			return reply, true, fmt.Errorf("runner replied %q", reply.Error)
		}
		if reply.Reclaimed {
			if err := rec.keep(os.Stdout, []byte("cv: runner reclaimed a workspace whose coordinator stopped checking in\n")); err != nil {
				return reply, true, err
			}
		}
		if reply.State == "" && !reply.Busy {
			if req.Action == "cancel" {
				return runnerReply{State: JobCancelled}, false, nil
			}
			if rec.Accepted {
				return reply, true, errors.New("runner no longer has the detached job")
			}
			if *snapshot == nil {
				var err error
				// What the inputs name and cannot be sent goes to
				// this job's log from here.
				cachePath := filepath.Join(filepath.Dir(filepath.Dir(job)), "runner-snapshot-"+req.Project+".json")
				cache := LoadSnapshotCache(cachePath)
				*snapshot, err = TakeSnapshot(context.Background(), &SnapshotArgs{Dir: project, Inputs: inputs, Cache: cache})
				if err != nil {
					return reply, true, err
				}
				if err := cache.Save(cachePath); err != nil {
					return reply, true, fmt.Errorf("saving runner snapshot cache: %w", err)
				}
				(*snapshot).Withheld = nil // only manifest entries cross the grant
			}
			if fileExists(filepath.Join(job, runnerCancelFile)) {
				continue
			}
			rec.State, rec.Snapshot = "syncing", (*snapshot).RootHash
			rec.Started = true
			if err := save(); err != nil {
				return reply, true, err
			}
			watchdog.Reset(2 * time.Minute)
			req.Action, req.Args, req.Snapshot = "start", args, *snapshot
			if err := sendRunnerFrame(in, &req); err != nil {
				return reply, false, err
			}
			if err := c.receive(&reply); err != nil {
				return reply, errors.Is(err, errRunnerReply), err
			}
			if len(reply.Need) > 0 {
				if err := sendRunnerBlobs(in, project, *snapshot, reply.Need); err != nil {
					return reply, !errors.Is(err, errRunnerWrite), err
				}
				if err := c.receive(&reply); err != nil {
					return reply, errors.Is(err, errRunnerReply), err
				}
			}
			if reply.Error != "" {
				return reply, true, fmt.Errorf("runner replied %q", reply.Error)
			}
			if reply.Busy {
				rec.Started = false // refused, so nothing started
			}
		}
		watchdog.Reset(30 * time.Second)
		if len(reply.Log) > 0 && !rec.LogCut {
			final := reply.State != "" && reply.State != JobRunning
			text, used := escapeRunnerOutput(reply.Log, final)
			if err := rec.keep(os.Stdout, text); err != nil {
				return reply, true, err
			}
			rec.Offset += int64(used)
		}
		switch {
		case !reply.Locked:
			lockedSince = time.Time{}
		case lockedSince.IsZero():
			lockedSince = time.Now()
		case time.Since(lockedSince) >= runnerLockWait:
			return reply, true, fmt.Errorf("the workspace lock has been held for %s; a cv process on the runner is stuck", runnerLockWait)
		}
		if reply.Busy {
			rec.State = "waiting for workspace"
		} else {
			rec.Accepted = rec.Accepted || reply.State != ""
			rec.State = string(reply.State)
			rec.SyncBytes, rec.SyncSeconds = reply.SyncBytes, reply.SyncSeconds
		}
		rec.LastContact = time.Now()
		if err := save(); err != nil {
			return reply, true, err
		}
		switch reply.State {
		case JobDone, JobFailed, JobCancelled, JobInterrupted:
			return reply, false, nil
		}
		if len(reply.Log) == runnerLogChunk && !rec.LogCut {
			continue // a backlog can be read without waiting a poll interval
		}
		time.Sleep(runnerPoll)
	}
}

// sendRunnerBlobs writes the contents the runner asked for. TreeBlobs hands
// over only a checked copy of each, so nothing else reaches the wire however
// the tree has changed since the snapshot.
var errRunnerWrite = errors.New("writing to runner")

func sendRunnerBlobs(w io.Writer, dir string, snapshot *Snapshot, need []string) error {
	entries := make(map[string]SnapshotEntry)
	for _, e := range snapshot.Entries {
		if e.Type == EntryFile {
			entries[e.SHA256] = e
		}
	}
	seen := make(map[string]bool)
	for _, digest := range need {
		if _, ok := entries[digest]; !ok || seen[digest] {
			return errors.New("runner requested a blob outside this transfer or requested it twice")
		}
		seen[digest] = true
	}
	blobs := snapshot.TreeBlobs(dir)
	for _, digest := range need {
		err := blobs.Fetch(context.Background(), []string{digest}, func(_ string, r io.Reader) error {
			if _, err := io.Copy(w, r); err != nil {
				return fmt.Errorf("%w: %v", errRunnerWrite, err)
			}
			return nil
		})
		if err != nil {
			return fmt.Errorf("sending snapshot files: %w", err)
		}
	}
	return nil
}
