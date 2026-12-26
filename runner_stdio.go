// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

const runnerLogChunk = 64 << 10

// ServeRunnerStdio is invoked by SSH using the runner owner's command. All
// writable cv state for this endpoint is kept below its configured root.
func ServeRunnerStdio(root string, in io.Reader, out io.Writer) error {
	if !filepath.IsAbs(root) {
		return errors.New("runner workspace root must be absolute")
	}
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		return err
	}
	if err := os.Setenv("CV_STATE_HOME", filepath.Join(root, "state")); err != nil {
		return err
	}
	ledger, err := OpenLedger("")
	if err != nil {
		return err
	}
	defer ledger.Close()
	// Reads of adjacent small blobs otherwise become individual pipe syscalls.
	in = bufio.NewReaderSize(in, runnerLogChunk)
	for {
		var req runnerRequest
		if err := readRunnerFrame(in, &req); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		reply, err := handleRunnerRequest(root, ledger, &req, in, out)
		if err != nil {
			reply = runnerReply{Error: err.Error()}
		}
		if err := sendRunnerFrame(out, &reply); err != nil {
			return err
		}
	}
}

type runnerSyncRecord struct {
	Bytes   int64
	Seconds float64
}

func handleRunnerRequest(root string, ledger *Ledger, req *runnerRequest, in io.Reader, out io.Writer) (runnerReply, error) {
	reply := runnerReply{}
	if req.Version != runnerProtocol {
		return reply, fmt.Errorf("runner protocol version %d, want %d", req.Version, runnerProtocol)
	}
	if !validDigest(req.Project) || !validDigest(req.Submission) || req.Offset < 0 ||
		(req.Action != "start" && req.Action != "status" && req.Action != "cancel") {
		return reply, errors.New("malformed runner request")
	}
	if req.Action == "start" && (req.Snapshot == nil || len(req.Args) == 0) {
		return reply, errors.New("runner start needs a snapshot and goal")
	}
	slot := filepath.Join(root, "workspaces", req.Project)
	if err := os.MkdirAll(slot, 0o700); err != nil {
		return reply, err
	}
	lock, err := os.OpenFile(filepath.Join(slot, "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return reply, err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return runnerReply{Busy: true}, nil
		}
		return reply, err
	}
	owner, err := ledger.SubmissionOwner(req.Submission)
	if err != nil {
		return reply, err
	}
	tree := filepath.Join(slot, "tree")
	record := filepath.Join(slot, req.Submission+".json")
	if owner == "" {
		var active string
		err := readJSONFile(filepath.Join(slot, "active.json"), &active)
		if err == nil {
			id, err := ledger.SubmissionOwner(active)
			if err != nil {
				return reply, err
			}
			if id != "" {
				st, err := JobStatusOf(id)
				if err != nil {
					return reply, err
				}
				if st.State == JobRunning && req.Action != "cancel" {
					return runnerReply{Busy: true}, nil
				}
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return reply, err
		}
		if req.Action != "start" {
			return reply, nil
		}
		ws, err := OpenWorkspace(tree, filepath.Join(slot, "tree.json"))
		if err != nil {
			return reply, err
		}
		start := time.Now()
		stats, err := ws.Sync(context.Background(), &SyncArgs{
			Snapshot: req.Snapshot,
			Blobs:    runnerBlobs{in: in, out: out, snapshot: req.Snapshot},
		})
		if err != nil {
			return reply, err
		}
		if err := writeJSONFile(record, &runnerSyncRecord{stats.FetchedBytes, time.Since(start).Seconds()}); err != nil {
			return reply, err
		}
		// Publish the reservation before asking cv to start. If the reply
		// disappears, the reservation and cv's submission key still name it.
		if err := writeJSONFile(filepath.Join(slot, "active.json"), &req.Submission); err != nil {
			return reply, err
		}
		exe, err := os.Executable()
		if err != nil {
			return reply, err
		}
		argv := append([]string{"-runner-work"}, req.Args...)
		startArgs := &StartJobArgs{Exe: exe, Dir: tree, Args: argv, Env: os.Environ(),
			Label: "runner leg", Submission: req.Submission}
		// Launch the detached cv while holding the workspace lock. An
		// asynchronous daemon request could outlive this SSH helper and
		// start after another submission has repopulated the workspace.
		job, err := StartJob(startArgs)
		if err != nil {
			return reply, err
		}
		owner = job.ID
	}
	if owner == "" {
		return reply, nil
	}
	dir, err := jobDir(owner)
	if err != nil {
		return reply, err
	}
	st, err := readJobStatusWithLedger(ledger, dir)
	if err != nil {
		return reply, err
	}
	if st.Dir != tree {
		return reply, errors.New("submission belongs to a different runner workspace")
	}
	if req.Action == "cancel" && st.State == JobRunning {
		if err := CancelJob(owner); err != nil {
			return reply, err
		}
		st, err = readJobStatusWithLedger(ledger, dir)
		if err != nil {
			return reply, err
		}
	}
	var syncRec runnerSyncRecord
	if err := readJSONFile(record, &syncRec); err != nil {
		return reply, err
	}
	reply.State, reply.Exit, reply.SyncBytes, reply.SyncSeconds = st.State, st.ExitCode, syncRec.Bytes, syncRec.Seconds
	log, err := os.Open(filepath.Join(dir, "log"))
	if err != nil {
		return reply, err
	}
	defer log.Close()
	reply.Log = make([]byte, runnerLogChunk)
	n, err := log.ReadAt(reply.Log, req.Offset)
	if err != nil && !errors.Is(err, io.EOF) {
		return reply, err
	}
	reply.Log = reply.Log[:n]
	if n == runnerLogChunk {
		reply.State = JobRunning // drain remaining bytes before the final verdict
	}
	return reply, nil
}

type runnerBlobs struct {
	in       io.Reader
	out      io.Writer
	snapshot *Snapshot
}

func (b runnerBlobs) Fetch(ctx context.Context, hashes []string, put func(string, io.Reader) error) error {
	if len(hashes) == 0 {
		return nil
	}
	if err := sendRunnerFrame(b.out, &runnerReply{Need: hashes}); err != nil {
		return err
	}
	sizes := make(map[string]int64)
	for _, e := range b.snapshot.Entries {
		if e.Type == EntryFile {
			sizes[e.SHA256] = e.Size
		}
	}
	for _, hash := range hashes {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := put(hash, io.LimitReader(b.in, sizes[hash])); err != nil {
			return err
		}
	}
	return nil
}
