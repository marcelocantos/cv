// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const (
	runnerWait       = 10 * time.Minute
	runnerPoll       = time.Second
	runnerRetry      = 3 * time.Second
	runnerProtocol   = 1
	maxRunnerFrame   = 64 << 20
	runnerCancelFile = "runner-cancel"
	runnerLegFile    = "runner-leg.json"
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
	Offset   int64  `json:"offset"`
	Binding  string `json:"binding"`
	Accepted bool   `json:"accepted"`
}

func readRunnerLeg(dir string) *RunnerLeg {
	var rec runnerRecord
	if readJSONFile(filepath.Join(dir, runnerLegFile), &rec) != nil {
		return nil
	}
	return &rec.RunnerLeg
}

func requestRunnerCancel(id, dir string) error {
	st, err := JobStatusOf(id)
	if err != nil {
		return err
	}
	if st.State != JobRunning {
		return fmt.Errorf("job %s is not running", id)
	}
	if err := os.WriteFile(filepath.Join(dir, runnerCancelFile), nil, 0o600); err != nil {
		return err
	}
	st, err = waitJobLedger(id)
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
	State       JobState `json:"state,omitempty"`
	Exit        int      `json:"exit,omitempty"`
	SyncBytes   int64    `json:"sync_bytes,omitempty"`
	SyncSeconds float64  `json:"sync_seconds,omitempty"`
	Log         []byte   `json:"log,omitempty"`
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
func RunRunnerLeg(name, dir string, args []string) (int, error) {
	runner, project, err := grantedRunner(name, dir)
	if err != nil {
		return 1, err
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
	req := runnerRequest{Version: runnerProtocol, Project: hashString(project), Submission: hashString(local.Submission)}
	var snapshot *Snapshot
	binding := hashString(project + "\x00" + runner.Destination + "\x00" + runner.Command)
	if rec.Binding != "" && rec.Binding != binding {
		return 1, fmt.Errorf("runner %s has changed since the job started", name)
	}
	if rec.Binding == "" {
		fmt.Fprintf(os.Stderr, "cv: running on runner %s\n", name)
	}
	rec.Binding = binding
	var unreachable time.Time
	rec.State = "connecting"
	for {
		if err := writeJSONFile(recordPath, &rec); err != nil {
			return 1, err
		}
		reply, failure, err := talkToRunner(runner, project, job, args, req, &rec, &snapshot, func() error {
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

func talkToRunner(runner runnerConfig, project, job string, args []string, req runnerRequest, rec *runnerRecord, snapshot **Snapshot, save func() error, unreachable time.Time) (runnerReply, bool, error) {
	var reply runnerReply
	cmd := exec.Command("ssh", "-T", "-S", "none", "-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=yes",
		"-o", "ForwardAgent=no", "-o", "ClearAllForwardings=yes", "-o", "PermitLocalCommand=no",
		"-o", "ConnectTimeout=8", "-o", "ServerAliveInterval=5", "-o", "ServerAliveCountMax=2", "--", runner.Destination, runner.Command)
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + os.Getenv("HOME")}
	if sock := os.Getenv("SSH_AUTH_SOCK"); sock != "" {
		cmd.Env = append(cmd.Env, "SSH_AUTH_SOCK="+sock)
	}
	in, err := cmd.StdinPipe()
	if err != nil {
		return reply, true, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		in.Close()
		return reply, true, err
	}
	if err := cmd.Start(); err != nil {
		return reply, false, err
	}
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()
	// Each exchange must make progress. This also bounds a live SSH
	// connection whose WSL process is wedged and answers no requests.
	firstWait := 30 * time.Second
	if !unreachable.IsZero() {
		firstWait = min(firstWait, max(0, runnerWait-time.Since(unreachable)))
	}
	watchdog := time.AfterFunc(firstWait, func() { _ = cmd.Process.Kill() })
	defer watchdog.Stop()
	for {
		req.Action, req.Args, req.Snapshot = "status", nil, nil
		if fileExists(filepath.Join(job, runnerCancelFile)) {
			req.Action = "cancel"
		}
		req.Offset = rec.Offset
		if err := sendRunnerFrame(in, &req); err != nil {
			return reply, false, err
		}
		reply = runnerReply{}
		if err := readRunnerFrame(out, &reply); err != nil {
			return reply, false, err
		}
		if reply.Error != "" {
			return reply, true, errors.New(reply.Error)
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
				*snapshot, err = TakeSnapshot(context.Background(), &SnapshotArgs{Dir: project})
				if err != nil {
					return reply, true, err
				}
				(*snapshot).Withheld = nil // only manifest entries cross the grant
			}
			if fileExists(filepath.Join(job, runnerCancelFile)) {
				continue
			}
			rec.State, rec.Snapshot = "syncing", (*snapshot).RootHash
			if err := save(); err != nil {
				return reply, true, err
			}
			watchdog.Reset(2 * time.Minute)
			req.Action, req.Args, req.Snapshot = "start", args, *snapshot
			if err := sendRunnerFrame(in, &req); err != nil {
				return reply, false, err
			}
			reply = runnerReply{}
			if err := readRunnerFrame(out, &reply); err != nil {
				return reply, false, err
			}
			if len(reply.Need) > 0 {
				if err := sendRunnerBlobs(in, job, project, *snapshot, reply.Need); err != nil {
					return reply, !errors.Is(err, errRunnerWrite), err
				}
				reply = runnerReply{}
				if err := readRunnerFrame(out, &reply); err != nil {
					return reply, false, err
				}
			}
			if reply.Error != "" {
				return reply, true, errors.New(reply.Error)
			}
		}
		watchdog.Reset(30 * time.Second)
		if len(reply.Log) > 0 {
			n, err := os.Stdout.Write(reply.Log)
			if err != nil {
				return reply, true, err
			}
			rec.Offset += int64(n)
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
		if len(reply.Log) == runnerLogChunk {
			continue // a backlog can be read without waiting a poll interval
		}
		time.Sleep(runnerPoll)
	}
}

// Verify each blob before putting a byte on the wire. The source tree can
// change between taking a snapshot and opening a blob. An on-disk spool
// keeps large inputs from taking proportional memory.
var errRunnerWrite = errors.New("writing to runner")

func sendRunnerBlobs(w io.Writer, job, dir string, snapshot *Snapshot, need []string) error {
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
		entry := entries[digest]
		err := blobs.Fetch(context.Background(), []string{digest}, func(_ string, r io.Reader) error {
			if entry.Size <= 1<<20 {
				var data bytes.Buffer
				if err := copyContent(&data, r, entry); err != nil {
					return err
				}
				if _, err := data.WriteTo(w); err != nil {
					return fmt.Errorf("%w: %v", errRunnerWrite, err)
				}
				return nil
			}
			f, err := os.CreateTemp(job, "runner-blob-")
			if err != nil {
				return err
			}
			defer os.Remove(f.Name())
			defer f.Close()
			if err := copyContent(f, r, entry); err != nil {
				return err
			}
			if _, err := f.Seek(0, io.SeekStart); err != nil {
				return err
			}
			if _, err := io.Copy(w, f); err != nil {
				return fmt.Errorf("%w: %v", errRunnerWrite, err)
			}
			return nil
		})
		if err != nil {
			return fmt.Errorf("sending snapshot file %q: %w", entry.Path, err)
		}
	}
	return nil
}
